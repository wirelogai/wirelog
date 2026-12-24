package handler

import (
	"sync"
	"time"
)

const (
	// maxBodies bounds the request bodies held at once. maxBodiesProject is one
	// project's part, and maxBodiesNetwork what one address may hold of the bodies that
	// it sends with public keys.
	maxBodies        = 128 << 20
	maxBodiesProject = 64 << 20
	maxBodiesNetwork = 8 << 20
	// smallBody may take as long as any request, which on a slow phone's connection an
	// ordinary batch does. A larger one with a public key has to arrive within bodyTime.
	smallBody = 64 << 10
	bodyTime  = 10 * time.Second
)

// bodies bounds the request bodies in memory, whoever sends them: everyone who
// opens a website has a key that lets them send some. A body that never ends is
// held for long, so whoever holds the most has to make room, not whoever sends next.
type bodies struct {
	projects, networks map[string]int64
	// open holds the bodies of public keys that are still being received.
	open                             map[*ingestRequest]struct{}
	total                            int64
	maxTotal, maxProject, maxNetwork int64
	// time is how long a body that is not small may take.
	time time.Duration
	mu   sync.Mutex
}

func newBodies() *bodies {
	return &bodies{
		projects: map[string]int64{}, networks: map[string]int64{}, open: map[*ingestRequest]struct{}{},
		maxTotal: maxBodies, maxProject: maxBodiesProject, maxNetwork: maxBodiesNetwork, time: bodyTime,
	}
}

// receiving lets a body be cut off until received is called.
func (b *bodies) receiving(in *ingestRequest) {
	if in.network == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.open[in] = struct{}{}
}

// received ends the time in which a body may be cut off. Whole says that all of it
// arrived. Otherwise the server reads on for a while after the answer, and without a
// deadline that would keep the connection for as long as the sender likes.
func (b *bodies) received(in *ingestRequest, whole bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.open, in)
	switch {
	case !whole:
		in.setDeadline(past())
	case in.hurried && !in.cut:
		in.setDeadline(time.Time{}) // it must not end the work that follows
	}
}

// past is a deadline that ends a read which is already waiting.
func past() time.Time { return time.Unix(1, 0) }

// take counts n more bytes of a body. It returns false when the body has to go.
func (b *bodies) take(in *ingestRequest, n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for !in.cut {
		var full func(*ingestRequest) bool
		switch {
		// A project may allow bodies larger than an address's part: one at a time.
		case in.network != "" && b.networks[in.network] > in.held && b.networks[in.network]+n > b.maxNetwork:
			full = func(other *ingestRequest) bool { return other.network == in.network }
		case b.projects[in.project.ID]+n > b.maxProject:
			full = func(other *ingestRequest) bool { return other.project.ID == in.project.ID }
		case b.total+n > b.maxTotal:
			full = func(*ingestRequest) bool { return true }
		default:
			b.add(in, n)
			if in.network != "" && in.held > smallBody && !in.hurried {
				in.hurried = true
				in.setDeadline(in.arrived.Add(b.time))
			}
			return true
		}
		b.cutLargest(in, n, full)
	}
	return false
}

// cutLargest cuts off the largest body of the address that holds the most. n more
// bytes of in count too, and it goes itself when no other holds more.
func (b *bodies) cutLargest(in *ingestRequest, n int64, full func(*ingestRequest) bool) {
	held := map[string]int64{in.network: n}
	for other := range b.open {
		if full(other) {
			held[other.network] += other.held
		}
	}
	largest, size := in, in.held+n
	if in.network == "" { // visitors make room for a secret key
		delete(held, "")
		size = 0
	}
	network, most := in.network, held[in.network]
	for other, bytes := range held {
		if bytes > most {
			network, most = other, bytes
		}
	}
	if network != in.network {
		size = 0
	}
	for other := range b.open {
		if full(other) && other.network == network && other.held > size {
			largest, size = other, other.held
		}
	}
	largest.cut = true
	delete(b.open, largest)
	b.add(largest, -largest.held)
	largest.setDeadline(past())
}

func (b *bodies) add(in *ingestRequest, n int64) {
	in.held += n
	b.total += n
	addTo(b.projects, in.project.ID, n)
	if in.network != "" {
		addTo(b.networks, in.network, n)
	}
}

func addTo(held map[string]int64, owner string, n int64) {
	held[owner] += n
	if held[owner] == 0 {
		delete(held, owner)
	}
}

// release says that a body is no longer needed.
func (b *bodies) release(in *ingestRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.open, in)
	b.add(in, -in.held)
}
