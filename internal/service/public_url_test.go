package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOnlyReachableNearby(t *testing.T) {
	t.Parallel()

	for address, want := range map[string]bool{
		"http://localhost:3000": true, "http://127.0.0.1": true, "http://[::1]:3000": true, "http://0.0.0.0": true,
		"http://192.168.1.5:3000": true, "http://10.0.0.1": true, "http://[fd00::1]": true, "http://169.254.0.1": true,
		"http://wirelog:3000": true, "http://nas.local": true, "https://logs.internal": true,
		"https://logs.example.com": false, "http://203.0.113.9:3000": false, "https://[2001:db8::1]": false,
	} {
		assert.Equal(t, want, OnlyReachableNearby(address), address)
	}
}
