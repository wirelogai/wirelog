//go:build !runtimetest

package main

import (
	"context"
	"net/http"

	"wirelog/internal/app"
	"wirelog/internal/gate"
)

// withTestAPI adds nothing: only test builds have extra routes.
func withTestAPI(_ context.Context, wirelog *app.App, _ *gate.Gate) http.Handler {
	return wirelog
}
