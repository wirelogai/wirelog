package handler

import (
	"bytes"
	"strconv"
	"testing"
	"time"

	"wirelog/internal/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sender is a request whose body is being received. An empty network means a secret key.
type sender struct {
	*ingestRequest

	deadlines []time.Time
}

func (b *bodies) send(project, network string, n int64) *sender {
	s := &sender{ingestRequest: &ingestRequest{project: &service.Project{ID: project}, network: network, arrived: time.Now()}}
	s.setDeadline = func(t time.Time) { s.deadlines = append(s.deadlines, t) }
	b.receiving(s.ingestRequest)
	b.take(s.ingestRequest, n)
	return s
}

func smallLimits() *bodies {
	b := newBodies()
	b.maxTotal, b.maxProject, b.maxNetwork = 100, 60, 20
	return b
}

func TestBodies_OneAddress(t *testing.T) {
	b := smallLimits()
	small, large := b.send("site", "a", 5), b.send("site", "a", 14)
	assert.False(t, small.cut || large.cut)

	next := b.send("site", "a", 2)
	assert.True(t, large.cut, "the largest makes room, not whoever sends next")
	assert.False(t, small.cut || next.cut)
	assert.Len(t, large.deadlines, 1, "it is not waited for")
	assert.True(t, large.deadlines[0].Before(time.Now()))
	assert.False(t, b.take(large.ingestRequest, 0), "a body that was cut off stays so")
	assert.EqualValues(t, 7, b.total)

	assert.False(t, b.send("other site", "b", 15).cut)
	assert.True(t, b.send("other site", "a", 15).cut, "an address has one part for all sites")

	whole := b.send("site", "c", 40)
	assert.False(t, whole.cut, "a project may allow bodies larger than an address's part")
	assert.False(t, b.send("site", "c", 1).cut)
	assert.True(t, whole.cut)
}

func TestBodies_ManyAddresses(t *testing.T) {
	b := smallLimits()
	fill := func(project string, n int) (all []*sender) {
		for i := range n {
			all = append(all, b.send(project, project+strconv.Itoa(i), 19))
		}
		return all
	}
	slow := fill("busy", 3) // 57 of 60
	visitor := b.send("busy", "visitor", 10)
	assert.False(t, visitor.cut, "an address that holds little can always send")
	assert.True(t, slow[0].cut || slow[1].cut || slow[2].cut)

	fill("busy", 1)
	fill("busy too", 3)
	assert.False(t, b.send("quiet", "visitor 2", 10).cut, "other sites have room when two fill all")
	assert.False(t, visitor.cut)
	assert.LessOrEqual(t, b.total, b.maxTotal)
}

func TestBodies_SecretKeys(t *testing.T) {
	b := smallLimits()
	server := b.send("site", "", 45)
	assert.False(t, server.cut, "a secret key has the project's part")
	visitor := b.send("site", "a", 10)
	assert.False(t, visitor.cut)
	assert.True(t, b.take(server.ingestRequest, 15), "and takes it back from visitors")
	assert.True(t, visitor.cut)
	assert.True(t, b.send("site", "b", 1).cut, "nobody else can make room")
	assert.True(t, b.send("site", "", 1).cut)
	assert.False(t, b.send("other", "", 40).cut)
}

// The largest bodies that the default policy allows, from one visitor.
func TestBodies_OneVisitorHoldsLittle(t *testing.T) {
	b := newBodies()
	for range 1000 {
		b.send("site", "a", 1<<20)
	}
	assert.EqualValues(t, 8<<20, b.total)
	assert.False(t, b.send("site", "a", 1000).cut)
	assert.False(t, b.send("site", "b", 1<<20).cut)
}

func TestBodies_Release(t *testing.T) {
	b := smallLimits()
	received := b.send("site", "a", 19)
	b.received(received.ingestRequest, true)
	assert.True(t, b.send("site", "a", 5).cut, "a whole body is not cut off")
	assert.False(t, received.cut)
	for _, s := range []*sender{received, b.send("site", "b", 3), b.send("site", "", 3)} {
		b.release(s.ingestRequest)
		b.release(s.ingestRequest)
	}
	assert.Zero(t, b.total)
	assert.Empty(t, b.projects)
	assert.Empty(t, b.networks)
	assert.Empty(t, b.open)
}

func TestBodies_Deadline(t *testing.T) {
	b := newBodies()
	small := b.send("site", "a", smallBody)
	assert.Empty(t, small.deadlines, "a slow phone may take as long as the server allows")
	assert.Empty(t, b.send("site", "", 1<<20).deadlines)

	large := b.send("site", "a", smallBody+1)
	b.take(large.ingestRequest, 1000)
	assert.Equal(t, []time.Time{large.arrived.Add(bodyTime)}, large.deadlines)
	b.received(large.ingestRequest, true)
	assert.Len(t, large.deadlines, 2)
	assert.Zero(t, large.deadlines[1], "the deadline must not end the work that follows")

	for _, n := range []int64{1, smallBody + 1} {
		broken := b.send("site", "a", n)
		b.received(broken.ingestRequest, false)
		assert.True(t, broken.deadlines[len(broken.deadlines)-1].Equal(past()), "the server must not wait for the rest of %d bytes", n)
	}
}

func TestReadBody(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 100)

	got, err := readBody(bytes.NewReader(payload), int64(len(payload)), 100, true)
	require.NoError(t, err)
	assert.Equal(t, payload, got)

	// Understated Content-Length still reads up to limit+1 to detect overflow.
	over := bytes.Repeat([]byte("b"), 105)
	got, err = readBody(bytes.NewReader(over), 20, 100, false)
	require.NoError(t, err)
	assert.Len(t, got, 101)

	// Unknown Content-Length falls back cleanly.
	got, err = readBody(bytes.NewReader(payload), -1, 100, false)
	require.NoError(t, err)
	assert.Equal(t, payload, got)
}
