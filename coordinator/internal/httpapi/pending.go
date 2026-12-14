// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package httpapi

import (
	"crypto/hpke"
	"sync"
	"time"

	apitypesv1 "github.com/edgelesssys/contrast/apitypes/apiv1"
)

const (
	// pendingTTL is how long the Coordinator keeps the state of an exchange for its follow-up request.
	pendingTTL = 2 * time.Minute
	// pendingMax bounds the number of exchanges kept at the same time.
	pendingMax = 1024
)

// Pending holds the state the Coordinator keeps for an exchange of two requests, until the follow-up request arrives.
//
// Exchanges are identified by the nonce they were started with.
// The cache is bounded in both lifetime and size, and it isn't shared between Coordinator instances.
// Losing an entry is therefore expected and benign: the follow-up request fails, and the client repeats the exchange.
type Pending[V any] struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu      sync.Mutex
	entries map[[apitypesv1.NonceSize]byte]pendingEntry[V]
}

type pendingEntry[V any] struct {
	value   V
	expires time.Time
}

// PendingKeys holds the ephemeral HPKE private keys the Coordinator handed out the public key of,
// until the follow-up request arrives that is sealed to it.
type PendingKeys = Pending[hpke.PrivateKey]

// NewPendingKeys returns an empty [PendingKeys].
func NewPendingKeys() *PendingKeys {
	return newPending[hpke.PrivateKey]()
}

// Nonces holds the nonces the Coordinator issued as a challenge, until the request that answers it arrives.
type Nonces = Pending[struct{}]

// NewNonces returns an empty [Nonces].
func NewNonces() *Nonces {
	return newPending[struct{}]()
}

func newPending[V any]() *Pending[V] {
	return &Pending[V]{
		ttl:     pendingTTL,
		max:     pendingMax,
		now:     time.Now,
		entries: make(map[[apitypesv1.NonceSize]byte]pendingEntry[V]),
	}
}

// Put stores the value for the exchange with the given nonce.
//
// It leaves the cache unchanged if a value that hasn't expired yet is already stored for that nonce.
func (p *Pending[V]) Put(nonce [apitypesv1.NonceSize]byte, value V) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	// The cache is bounded by a small maximum, so walking it is cheap.
	now := p.now()
	if pending, ok := p.entries[nonce]; ok && pending.expires.After(now) {
		return false
	}
	delete(p.entries, nonce)
	var oldest [apitypesv1.NonceSize]byte
	var oldestExpires time.Time
	for candidate, pending := range p.entries {
		if !pending.expires.After(now) {
			delete(p.entries, candidate)
			continue
		}
		if oldestExpires.IsZero() || pending.expires.Before(oldestExpires) {
			oldest, oldestExpires = candidate, pending.expires
		}
	}
	// At most one entry is added per call, so dropping one keeps the cache within its bound.
	if len(p.entries) >= p.max {
		delete(p.entries, oldest)
	}
	p.entries[nonce] = pendingEntry[V]{value: value, expires: now.Add(p.ttl)}
	return true
}

// Take returns the value stored for the exchange with the given nonce, and removes it from the cache.
//
// A value can thus be used for a single follow-up request only.
// It returns false if there is no such value, because it expired, was dropped, was used already, or never existed.
func (p *Pending[V]) Take(nonce [apitypesv1.NonceSize]byte) (V, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	pending, ok := p.entries[nonce]
	if !ok {
		var zero V
		return zero, false
	}
	delete(p.entries, nonce)
	if !pending.expires.After(p.now()) {
		var zero V
		return zero, false
	}
	return pending.value, true
}
