package schema

// reservedHeaders are the AMQP header keys paota itself writes and reads
// (see the AMQP broker and the task registrar). Custom headers in
// Signature.Headers never use them: on the wire they would overwrite paota's
// metadata, and a "task_name" header switches the consumer to header mode.
var reservedHeaders = map[string]struct{}{
	"uuid": {}, "task_name": {}, "retry_count": {}, "retry_timeout": {}, "timeout": {},
	"wait_time": {}, "retries_done": {}, "routing_key": {}, "priority": {},
	"ignore_if_unregistered": {}, "created_at": {}, "eta": {},
}

// IsReservedHeader reports whether key is one of paota's own AMQP header keys.
func IsReservedHeader(key string) bool {
	_, ok := reservedHeaders[key]
	return ok
}

// MergeCustomHeaders copies custom into table, skipping reserved keys and keys
// table already has. table must not be nil.
func MergeCustomHeaders(table map[string]interface{}, custom map[string]string) {
	for k, v := range custom {
		if IsReservedHeader(k) {
			continue
		}
		if _, taken := table[k]; taken {
			continue
		}
		table[k] = v
	}
}

// CleanHeaders returns a copy of custom without reserved keys, or nil when
// nothing is left.
func CleanHeaders(custom map[string]string) map[string]string {
	var out map[string]string
	for k, v := range custom {
		if IsReservedHeader(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(custom))
		}
		out[k] = v
	}
	return out
}

// CustomHeaders returns the string-valued, non-reserved entries of an AMQP
// header table (such as a W3C traceparent), or nil when there are none.
func CustomHeaders(table map[string]interface{}) map[string]string {
	var out map[string]string
	for k, v := range table {
		s, ok := v.(string)
		if !ok || IsReservedHeader(k) {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[k] = s
	}
	return out
}
