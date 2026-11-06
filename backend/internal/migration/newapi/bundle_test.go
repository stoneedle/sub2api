package newapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBundleStreamingFingerprintPreservesExistingArchiveContract(t *testing.T) {
	b, m := userBundleFixture(t)
	b.Tables["logs"].rows = []json.RawMessage{
		json.RawMessage(`{ "id": 2, "n": 9007199254740993, "text": "<source>&\u2028", "nested": {"retained":true} }`),
		json.RawMessage(`{"id":1,"amount":0.0000000000000000001}`),
	}
	b.Inventory.RowCounts["logs"] = 2
	// Independent reference is the OLD persisted contract, not the new table
	// marshaler. It protects all existing reviewed mappings/media/page receipts.
	original := struct {
		Format    string                       `json:"format"`
		Inventory Inventory                    `json:"inventory"`
		Tables    map[string][]json.RawMessage `json:"tables"`
	}{b.Format, b.Inventory, map[string][]json.RawMessage{}}
	for name, table := range b.Tables {
		original.Tables[name] = table.rows
	}
	canonical, err := json.Marshal(original)
	require.NoError(t, err)
	digest := sha256.Sum256(canonical)
	expected := hex.EncodeToString(digest[:])
	memoryHash, err := b.Fingerprint()
	require.NoError(t, err)
	assert.Equal(t, expected, memoryHash)
	// The original archives were pretty-printed; whitespace must not change the
	// canonical digest, numbers, escapes, row order or unknown historical fields.
	archive, err := json.MarshalIndent(original, "", "  ")
	require.NoError(t, err)
	loaded, err := readBundle(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	actual, err := loaded.Fingerprint()
	require.NoError(t, err)
	assert.Equal(t, expected, actual)
	logs, err := decodeRows[struct {
		ID     int64       `json:"id"`
		N      json.Number `json:"n"`
		Text   string      `json:"text"`
		Amount json.Number `json:"amount"`
	}](loaded, "logs")
	require.NoError(t, err)
	require.Len(t, logs, 2)
	assert.Equal(t, int64(2), logs[0].ID)
	assert.Equal(t, "9007199254740993", logs[0].N.String())
	assert.Equal(t, "<source>&\u2028", logs[0].Text)
	assert.Equal(t, "0.0000000000000000001", logs[1].Amount.String())
	m.BundleSHA256 = expected
	plan, err := PlanUsers(loaded, m)
	require.NoError(t, err)
	assert.True(t, plan.Ready)
	assert.Equal(t, "1.00000200", plan.Users[0].Balance)
}

func TestBundleReaderRejectsAmbiguousOrIncompleteSnapshots(t *testing.T) {
	b, _ := userBundleFixture(t)
	raw, err := json.Marshal(b)
	require.NoError(t, err)
	valid := string(raw)
	for _, tc := range []struct{ name, input, want string }{
		{"duplicate root", strings.Replace(valid, `{"format":`, `{"format":"other","format":`, 1), "duplicate"},
		{"unknown root", strings.Replace(valid, `{"format":`, `{"unknown":true,"format":`, 1), "unknown"},
		{"duplicate table", strings.Replace(valid, `"abilities":[]`, `"abilities":[],"abilities":[]`, 1), "duplicate source table"},
		{"unknown table", strings.Replace(valid, `"abilities":[]`, `"extra":[]`, 1), "unclassified"},
		{"missing table", strings.Replace(valid, `"abilities":[],`, "", 1), "not a complete"},
		{"null table", strings.Replace(valid, `"logs":[]`, `"logs":null`, 1), "structure"},
		{"row count mismatch", strings.Replace(valid, `"logs":0`, `"logs":1`, 1), "row count mismatch"},
		{"non-object row", strings.Replace(valid, `"logs":[]`, `"logs":[1]`, 1), "JSON objects"},
		{"truncated", valid[:len(valid)-1], "invalid private bundle"},
		{"second value", valid + ` {"not":"another snapshot"}`, "exactly one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEqual(t, valid, tc.input)
			_, err := readBundle(strings.NewReader(tc.input), int64(len(tc.input)))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestBundleReaderDetectsMutationOfUnmodeledHistoricalRows(t *testing.T) {
	b, _ := userBundleFixture(t)
	b.Tables["logs"].rows = []json.RawMessage{json.RawMessage(`{"id":1,"archive":"sealed-history","bearer":"never-print-this-code"}`)}
	b.Inventory.RowCounts["logs"] = 1
	archive, err := json.Marshal(b)
	require.NoError(t, err)
	loaded, err := readBundle(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	at := bytes.Index(archive, []byte("sealed-history"))
	require.NotEqual(t, -1, at)
	archive[at] = 'X'
	_, err = loaded.Fingerprint()
	require.ErrorContains(t, err, "changed after opening")
	assert.NotContains(t, err.Error(), "never-print-this-code")
	_, err = decodeRows[map[string]any](loaded, "logs")
	require.ErrorContains(t, err, "changed after opening")
}
