// Package handler answers HTTP requests.
package handler

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
)

// encodeJSON writes v as JSON to w, logging any encoding error.
// Used for best-effort HTTP response writes where the caller has
// already set headers and cannot meaningfully handle a write failure.
func encodeJSON(w http.ResponseWriter, v any) {
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		log.Printf("json encode error: %v", err)
	}
}

// writeBytes writes b to w, logging any write error.
// Used for best-effort HTTP response writes.
func writeBytes(w io.Writer, b []byte) {
	_, err := w.Write(b)
	if err != nil {
		log.Printf("response write error: %v", err)
	}
}
