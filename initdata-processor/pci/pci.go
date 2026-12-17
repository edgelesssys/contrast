// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package pci

import (
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// VerifyGPUCount checks the guest PCI inventory independently of driver binding.
// Count both display controllers and processing accelerators, including devices
// that the NVIDIA driver cannot enumerate or attest.
//
// Call with os.DirFS("/sys/bus/pci/devices").
func VerifyGPUCount(devices fs.FS, expected uint) error {
	entries, err := fs.ReadDir(devices, ".")
	if err != nil {
		return fmt.Errorf("enumerating PCI devices: %w", err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("empty guest PCI inventory")
	}
	var count uint
	for _, entry := range entries {
		class, err := fs.ReadFile(devices, entry.Name()+"/class")
		if err != nil {
			return fmt.Errorf("reading PCI class for %s: %w", entry.Name(), err)
		}
		code, err := strconv.ParseUint(strings.TrimSpace(string(class)), 0, 24)
		if err != nil {
			return fmt.Errorf("invalid PCI class for %s: %w", entry.Name(), err)
		}
		// The high byte is the PCI base class: 0x03 for display controllers,
		// 0x12 for processing accelerators. The low bytes describe subtypes.
		switch code >> 16 {
		case 0x03, 0x12:
			count++
		}
	}
	if count != expected {
		return fmt.Errorf("expected %d GPUs, guest PCI inventory contains %d display controllers or processing accelerators", expected, count)
	}
	return nil
}
