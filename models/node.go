package models

import (
	"errors"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

type NodeID = common.Address

// ErrRegistryStale is returned by Has when the registry has not been refreshed within maxAge.
var ErrRegistryStale = errors.New("registry is stale")

// NodeRegistry contains a set of known Ethereum addresses refreshed periodically.
type NodeRegistry struct {
	registry    map[NodeID]struct{}
	lock        sync.RWMutex
	lastUpdated time.Time
	maxAge      time.Duration
}

func NewNodeRegistry(maxAge time.Duration) *NodeRegistry {
	return &NodeRegistry{
		registry: make(map[NodeID]struct{}),
		maxAge:   maxAge,
	}
}

// Replace atomically swaps the registry contents and records updatedAt.
func (c *NodeRegistry) Replace(ids []NodeID, updatedAt time.Time) {
	next := make(map[NodeID]struct{}, len(ids))
	for _, id := range ids {
		next[id] = struct{}{}
	}

	c.lock.Lock()
	defer c.lock.Unlock()

	c.registry = next
	c.lastUpdated = updatedAt
}

// Has reports whether id is in the registry when lastUpdated is within maxAge of now.
// It returns ErrRegistryStale if the registry has not been updated recently enough.
func (c *NodeRegistry) Has(id NodeID, now time.Time) (bool, error) {
	c.lock.RLock()
	defer c.lock.RUnlock()

	if c.lastUpdated.IsZero() || now.After(c.lastUpdated.Add(c.maxAge)) {
		return false, ErrRegistryStale
	}
	_, ok := c.registry[id]
	return ok, nil
}

func (c *NodeRegistry) LastUpdated() time.Time {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.lastUpdated
}
