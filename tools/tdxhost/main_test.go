// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build linux

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBits(t *testing.T) {
	assert := assert.New(t)
	v := uint64(0x8000_0001_0000_0802)
	assert.Equal(uint64(1), bits(v, 1, 1))
	assert.Equal(uint64(1), bits(v, 11, 11))
	assert.Equal(uint64(0), bits(v, 0, 0))
	assert.Equal(uint64(0x8000_0001), bits(v, 63, 32))
	assert.Equal(uint64(0x0000_0802), bits(v, 31, 0))
	assert.Equal(v, bits(v, 63, 0))
}

func TestRunSkipsChildrenOfFailedChecks(t *testing.T) {
	pass := func() (status, string) { return statusPass, "" }
	fail := func() (status, string) { return statusFail, "nope" }
	results := run([]check{
		{name: "a", run: pass, children: []check{{name: "a1", run: fail}}},
		{name: "b", run: fail, children: []check{{name: "b1", run: pass, children: []check{{name: "b11", run: pass}}}}},
	}, 0)

	var got []string
	for _, r := range results {
		got = append(got, r.Name+":"+string(r.Status))
	}
	assert.Equal(t, []string{"a:pass", "a1:fail", "b:fail", "b1:skip", "b11:skip"}, got)
	assert.Equal(t, 2, results[4].depth)
}
