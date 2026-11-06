package newapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// Source request admission has one interpretation shared by routing defaults
// and imported access. This is a conversion plan, never a second limiter.
type sourceRequestLimits struct {
	enabled bool
	counts  [2]int64
	groups  map[string][2]int64
}

func readSourceRequestLimits(b Bundle) (*sourceRequestLimits, error) {
	rows, err := decodeRows[struct{ Key, Value string }](b, "options")
	if err != nil {
		return nil, err
	}
	values := map[string]string{
		"ModelRequestRateLimitEnabled": "false", "ModelRequestRateLimitDurationMinutes": "1",
		"ModelRequestRateLimitCount": "0", "ModelRequestRateLimitSuccessCount": "1000", "ModelRequestRateLimitGroup": "{}",
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if _, relevant := values[row.Key]; !relevant {
			continue
		}
		if seen[row.Key] {
			return nil, errors.New("duplicate source request rate option; refusing ambiguous admission policy")
		}
		seen[row.Key] = true
		values[row.Key] = row.Value
	}
	p := &sourceRequestLimits{enabled: values["ModelRequestRateLimitEnabled"] == "true", groups: map[string][2]int64{}}
	// Inactive counters are not an admission policy.
	if !p.enabled {
		return p, nil
	}
	minutes, err := strconv.ParseInt(values["ModelRequestRateLimitDurationMinutes"], 10, 64)
	if err != nil || minutes != 1 {
		return nil, errors.New("native RPM mapping requires a one-minute source request window; review other windows explicitly rather than dividing or rounding a cap")
	}
	for i, key := range []string{"ModelRequestRateLimitCount", "ModelRequestRateLimitSuccessCount"} {
		v, err := strconv.ParseInt(values[key], 10, 64)
		if err != nil || v < 0 {
			return nil, fmt.Errorf("invalid source request limit %s", key)
		}
		p.counts[i] = v
	}
	if err := json.Unmarshal([]byte(values["ModelRequestRateLimitGroup"]), &p.groups); err != nil {
		return nil, errors.New("invalid source group request limits")
	}
	for group, counts := range p.groups {
		if group == "" || counts[0] < 0 || counts[1] < 1 {
			return nil, errors.New("invalid source group request limits")
		}
	}
	return p, nil
}

func (p *sourceRequestLimits) rpm(group string) (int, error) {
	if !p.enabled {
		return 0, nil
	}
	counts := p.counts
	if override, ok := p.groups[group]; ok {
		counts = override
	}
	// Native counts admitted attempts, not successful responses. If the source
	// configured both caps, use the smaller positive cap, never their sum.
	cap := counts[1]
	if counts[0] > 0 && (cap == 0 || counts[0] < cap) {
		cap = counts[0]
	}
	if cap > math.MaxInt32 {
		return 0, errors.New("source request cap cannot be represented by native signed int32 RPM; explicit cap disposition required")
	}
	return int(cap), nil
}

func (p *sourceRequestLimits) ceiling(groups []string) (int, error) {
	ceiling := 0
	unlimited := false
	for _, group := range groups {
		rpm, err := p.rpm(group)
		if err != nil {
			return 0, err
		}
		unlimited = unlimited || rpm == 0
		if rpm > ceiling {
			ceiling = rpm
		}
	}
	// An explicitly unlimited eligible group remains unlimited.
	if unlimited {
		return 0, nil
	}
	return ceiling, nil
}

func nativeRequestRateDifference() Finding {
	return Finding{Code: "NATIVE_REQUEST_RPM_SEMANTICS", Detail: "native fixed-minute admission RPM counts later upstream failures and fails open on Redis errors; each (user,group) has its reviewed cap and the user's shared ceiling is the largest eligible cap (0 if any eligible cap is unlimited). Source success-only sliding history and group-selected thresholds on one shared history are retired; no source counter state is imported"}
}
