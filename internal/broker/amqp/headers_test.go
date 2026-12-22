package amqp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/surendratiwari3/paota/schema"
)

const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

func TestPublishCarriesCustomHeadersWithFullSignatureBody(t *testing.T) {
	b, prov := testBroker(brokerConfig())
	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		UUID: "task_1", Name: "sendEmail",
		Headers: map[string]string{"traceparent": tp, "task_name": "spoofed"},
	}))
	_, msg := prov.lastPublish()

	assert.Equal(t, tp, msg.Headers["traceparent"], "custom header on the wire")
	assert.NotContains(t, msg.Headers, "task_name",
		"a reserved key must not reach the headers: it would switch the consumer to header mode")
	var decoded schema.Signature
	require.NoError(t, json.Unmarshal(msg.Body, &decoded))
	assert.Equal(t, tp, decoded.Headers["traceparent"], "custom header in the body")
}

func TestPublishCarriesCustomHeadersWithRawArgs(t *testing.T) {
	b, prov := testBroker(brokerConfig())
	require.NoError(t, b.Publish(context.Background(), &schema.Signature{
		UUID: "task_1", Name: "sendEmail", RawArgs: json.RawMessage(`{"to":"x"}`),
		Headers: map[string]string{"traceparent": tp, "uuid": "spoofed"},
	}))
	_, msg := prov.lastPublish()
	assert.Equal(t, tp, msg.Headers["traceparent"])
	assert.Equal(t, "task_1", msg.Headers["uuid"], "paota's own header kept")
	assert.Equal(t, "sendEmail", msg.Headers["task_name"])
}

func TestPublishBodyDropsReservedCustomHeadersWithoutTouchingCaller(t *testing.T) {
	b, prov := testBroker(brokerConfig())
	custom := map[string]string{"traceparent": tp, "task_name": "spoofed"}
	require.NoError(t, b.Publish(context.Background(), &schema.Signature{UUID: "u", Name: "n", Headers: custom}))
	_, msg := prov.lastPublish()
	var decoded schema.Signature
	require.NoError(t, json.Unmarshal(msg.Body, &decoded))
	assert.Equal(t, map[string]string{"traceparent": tp}, decoded.Headers)
	assert.Equal(t, "spoofed", custom["task_name"], "caller's map modified")
}
