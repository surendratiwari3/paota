package schema

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeCustomHeadersNeverOverwrites(t *testing.T) {
	table := map[string]interface{}{"task_name": "real", "x-app": "app"}
	MergeCustomHeaders(table, map[string]string{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"task_name":   "spoofed", // reserved
		"uuid":        "spoofed", // reserved, not yet in the table
		"x-app":       "other",   // already present
	})
	assert.Equal(t, "real", table["task_name"])
	assert.Equal(t, "app", table["x-app"])
	assert.NotContains(t, table, "uuid")
	assert.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", table["traceparent"])
}

func TestCustomHeadersSkipsReservedAndNonStrings(t *testing.T) {
	got := CustomHeaders(map[string]interface{}{
		"task_name": "t", "retry_count": 3, "traceparent": "tp", "tracestate": "ts", "x-num": 7,
	})
	assert.Equal(t, map[string]string{"traceparent": "tp", "tracestate": "ts"}, got)
	assert.Nil(t, CustomHeaders(map[string]interface{}{"task_name": "t"}))
	assert.Nil(t, CustomHeaders(nil))
}

func TestSignatureHeadersJSONRoundTrip(t *testing.T) {
	b, err := json.Marshal(&Signature{Name: "n", Headers: map[string]string{"traceparent": "tp"}})
	require.NoError(t, err)
	var back Signature
	require.NoError(t, json.Unmarshal(b, &back))
	assert.Equal(t, "tp", back.Headers["traceparent"])

	b, err = json.Marshal(&Signature{Name: "n"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "Headers", "empty headers must not change the wire format")
}

func TestCleanHeaders(t *testing.T) {
	in := map[string]string{"traceparent": "tp", "task_name": "x"}
	assert.Equal(t, map[string]string{"traceparent": "tp"}, CleanHeaders(in))
	assert.Equal(t, "x", in["task_name"], "the input map must not be modified")
	assert.Nil(t, CleanHeaders(map[string]string{"uuid": "u"}))
}
