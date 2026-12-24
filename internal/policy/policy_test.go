package policy

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCompiledPolicy_BlockedIPs(t *testing.T) {
	t.Parallel()

	assert.False(t, Compile(&Policy{}).IsIPBlocked("10.0.0.1"))
	p := Compile(&Policy{BlockedCIDRs: []string{"10.0.0.0/8", "not-a-cidr", "2001:db8::/32"}})
	for ip, want := range map[string]bool{
		"10.1.2.3": true, "2001:db8::1": true, "11.0.0.1": false, "": false, "garbage": false,
	} {
		assert.Equal(t, want, p.IsIPBlocked(ip), ip)
	}
}

func TestCompiledPolicy_BlockedUserAgents(t *testing.T) {
	t.Parallel()

	assert.False(t, Compile(&Policy{}).IsUABlocked("BadBot/1.0"))
	p := Compile(&Policy{BlockedUAs: []string{"BadBot/1.0"}})
	assert.True(t, p.IsUABlocked("BadBot/1.0"))
	assert.False(t, p.IsUABlocked("GoodBot/1.0"))
}
