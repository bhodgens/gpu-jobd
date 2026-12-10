package transport

import (
	"sync"
)

// sessionMu serializes session creation on the shared TCP client:
// NewSession on one ssh.Client is not safe for concurrent use (x/crypto
// multiplexes channels on the connection, but simultaneous opens from
// multiple goroutines race the write path and can drop channel data -
// observed as intermittent empty/NUL stdout from `echo` on a live host).

var sessionMus sync.Map // host key -> *sync.Mutex

func sessionLock(key string) *sync.Mutex {
	mu, _ := sessionMus.LoadOrStore(key, &sync.Mutex{})
	return mu.(*sync.Mutex)
}
