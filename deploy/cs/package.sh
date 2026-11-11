#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 ]]; then
  printf 'Usage: bash deploy/cs/package.sh <new-output-directory>\n' >&2
  exit 2
fi
root=$(git rev-parse --show-toplevel)
cd -- "$root"
if [[ -n $(git status --porcelain) ]]; then
  printf 'Commit the reviewed release before packaging.\n' >&2
  exit 1
fi
sha=$(git rev-parse HEAD)
mkdir -p -- "$1"
out=$(cd -- "$1" && pwd)
if [[ -e "$out/source" || -e "$out/release" ]]; then
  printf 'Use a new output directory; existing evidence is not overwritten.\n' >&2
  exit 1
fi
mkdir -p -- "$out/source" "$out/release"
git archive "$sha" | tar -xf - -C "$out/source"

# An archive excludes local configuration, credentials and ignored build inputs.
(
  cd -- "$out/source/frontend"
  pnpm install --frozen-lockfile
  pnpm run build
)
version=$(python -c 'from pathlib import Path; print(Path("backend/cmd/server/VERSION").read_text().strip())')
stamp=$(git show -s --format=%cI "$sha")
(
  cd -- "$out/source/backend"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -tags embed -trimpath \
    -ldflags="-s -w -X main.Version=${version}-cs.${sha:0:9} -X main.Commit=$sha -X main.Date=$stamp -X main.BuildType=source" \
    -o "$out/source/sub2api" ./cmd/server
)

# Pull explicitly, then freeze the base image digests used by the package.
docker pull alpine:3.21
docker pull postgres:18-alpine
docker pull postgres:18-bookworm
docker pull redis:8-alpine
alpine=$(docker image inspect alpine:3.21 --format '{{index .RepoDigests 0}}')
# The app's Alpine clients need matching libc; the server uses Bookworm so
# initialization also works with the target's old kernel and default seccomp.
postgres_tools=$(docker image inspect postgres:18-alpine --format '{{index .RepoDigests 0}}')
image="sub2api-cs:$sha"
docker build --platform linux/amd64 --file "$out/source/Dockerfile.goreleaser" \
  --build-arg "ALPINE_IMAGE=$alpine" --build-arg "POSTGRES_IMAGE=$postgres_tools" \
  --label "org.opencontainers.image.source=https://github.com/stoneedle/sub2api" \
  --label "org.opencontainers.image.revision=$sha" \
  --tag "$image" "$out/source"
MSYS_NO_PATHCONV=1 docker run --rm "$image" /app/sub2api --version
docker run --rm "$image" pg_dump --version
docker run --rm "$image" psql --version

cp -- "$out/source/deploy/cs/compose.yaml" "$out/source/deploy/cs/nginx.conf" \
  "$out/source/deploy/cs/env.example" "$out/source/deploy/cs/renew-certificate.sh" \
  "$out/release/"
docker save "$image" postgres:18-bookworm redis:8-alpine | gzip -3 > "$out/release/images.tar.gz"
RELEASE_SHA="$sha" RELEASE_IMAGE="$image" RELEASE_ARCHIVE="$out/release/images.tar.gz" python - <<'PY' > "$out/release/manifest.json"
import hashlib, json, os, subprocess, tarfile
config_ids = {}
with tarfile.open(os.environ["RELEASE_ARCHIVE"], "r:gz") as archive:
    for entry in json.load(archive.extractfile("manifest.json")):
        config_id = "sha256:" + hashlib.sha256(archive.extractfile(entry["Config"]).read()).hexdigest()
        for tag in entry["RepoTags"]:
            config_ids[tag] = config_id
names = {"sub2api": os.environ["RELEASE_IMAGE"], "postgres": "postgres:18-bookworm", "redis": "redis:8-alpine"}
images = {}
for service, name in names.items():
    value = json.loads(subprocess.check_output(["docker", "image", "inspect", name]))[0]
    images[service] = {"name": name, "config_id": config_ids[name], "source_store_id": value["Id"], "digests": value.get("RepoDigests", [])}
print(json.dumps({"commit": os.environ["RELEASE_SHA"], "images": images}, indent=2))
PY
(
  cd -- "$out/release"
  sha256sum compose.yaml nginx.conf env.example renew-certificate.sh images.tar.gz manifest.json > SHA256SUMS
)
printf 'Release: %s/release\nCommit: %s\n' "$out" "$sha"
