package js

import "zap-proto.io/zip/internal/jsonenc"

// jsonMarshal / jsonUnmarshal route through zip's jsonenc package so the
// embedded-JS bridge uses the same JSON impl as the edge — one wire format,
// one way to encode it.
func jsonMarshal(v any) ([]byte, error)   { return jsonenc.Marshal(v) }
func jsonUnmarshal(b []byte, v any) error { return jsonenc.Unmarshal(b, v) }
