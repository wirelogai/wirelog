package handler

import (
	"net/http"
	"sync"
)

const (
	// maxAnswers bounds the answers held until slow readers have taken them, and
	// maxAnswersEach those of one caller, so that one project can't use up the room
	// of the others. Three of the largest answers fit in a caller's part.
	maxAnswers     = 128 << 20
	maxAnswersEach = 32 << 20
	// smallAnswer is always sent: rate limits keep their number low.
	smallAnswer = 64 << 10
)

// heldBytes bounds what is held in memory for clients that send or read slowly,
// in all and for each owner.
type heldBytes struct {
	owners        map[string]int64
	total         int64
	max, maxOwner int64
	mu            sync.Mutex
}

func newHeldBytes(maxTotal, maxOwner int64) *heldBytes {
	return &heldBytes{owners: map[string]int64{}, max: maxTotal, maxOwner: maxOwner}
}

// take counts n more bytes for owner, or returns false when there is no room.
func (h *heldBytes) take(owner string, n int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.total+n > h.max || h.owners[owner]+n > h.maxOwner {
		return false
	}
	h.total += n
	h.owners[owner] += n
	return true
}

func (h *heldBytes) giveBack(owner string, n int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.total -= n
	h.owners[owner] -= n
	if h.owners[owner] == 0 {
		delete(h.owners, owner)
	}
}

// Answers bounds the large answers that are being sent. Handlers share it.
type Answers struct{ held *heldBytes }

// NewAnswers returns the limits for answers.
func NewAnswers() *Answers { return &Answers{newHeldBytes(maxAnswers, maxAnswersEach)} }

var errAnswersUnread = &queryError{"earlier answers are still being read. Try again when they are done", http.StatusTooManyRequests}

// hold makes room for an answer of size bytes until release is called.
func (a *Answers) hold(caller string, size int) (release func(), err error) {
	if size <= smallAnswer {
		return func() {}, nil
	}
	if !a.held.take(caller, int64(size)) {
		return nil, errAnswersUnread
	}
	return func() { a.held.giveBack(caller, int64(size)) }, nil
}
