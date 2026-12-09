package crypto

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// HLC is a hybrid logical clock timestamp. Every synced change carries one
// inside its encrypted payload: it orders concurrent edits across devices,
// and lets a device notice the server replaying an older version.
type HLC struct {
	Wall    int64  `json:"w"` // unix milliseconds
	Counter uint32 `json:"c"`
	Node    string `json:"n"` // device id: breaks ties deterministically
}

// Compare orders timestamps: -1 if a < b, 0 if equal, 1 if a > b.
func (a HLC) Compare(b HLC) int {
	switch {
	case a.Wall != b.Wall:
		return cmp(a.Wall < b.Wall)
	case a.Counter != b.Counter:
		return cmp(a.Counter < b.Counter)
	default:
		return strings.Compare(a.Node, b.Node)
	}
}

func cmp(less bool) int {
	if less {
		return -1
	}
	return 1
}

// MaxClockSkew is how far in the future a remote timestamp may be before it
// is refused (so one device with a wrong clock cannot drag all others along).
const MaxClockSkew = 24 * time.Hour

// ErrClockSkew is returned for remote timestamps too far in the future.
var ErrClockSkew = errors.New("remote timestamp is too far in the future")

// Clock issues increasing HLC timestamps for one device.
type Clock struct {
	mu   sync.Mutex
	last HLC
	now  func() time.Time
}

// NewClock starts a clock for node, continuing after last (persisted).
func NewClock(node string, last HLC) *Clock {
	last.Node = node
	return &Clock{last: last, now: time.Now}
}

// Now returns a timestamp after every one this clock has issued or seen.
func (c *Clock) Now() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	pt := c.now().UnixMilli()
	if pt > c.last.Wall {
		c.last.Wall, c.last.Counter = pt, 0
	} else {
		c.last.Counter++
	}
	return c.last
}

// Observe moves the clock past a timestamp received from another device.
func (c *Clock) Observe(remote HLC) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	pt := c.now().UnixMilli()
	if remote.Wall > pt+MaxClockSkew.Milliseconds() {
		return ErrClockSkew
	}
	wall := max(c.last.Wall, remote.Wall, pt)
	switch {
	case wall == c.last.Wall && wall == remote.Wall:
		c.last.Counter = max(c.last.Counter, remote.Counter) + 1
	case wall == c.last.Wall:
		c.last.Counter++
	case wall == remote.Wall:
		c.last.Counter = remote.Counter + 1
	default:
		c.last.Counter = 0
	}
	c.last.Wall = wall
	return nil
}

// Last is the latest timestamp (persist it to continue after a restart).
func (c *Clock) Last() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}
