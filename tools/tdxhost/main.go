// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

//go:build linux

// tdxhost checks whether a host is correctly configured to run Intel TDX guests.
//
// It is modeled after the `ok` subcommand of AMD's snphost tool. The checks follow the
// Intel TDX Enabling Guide: https://cc-enabling.trustedservices.intel.com/intel-tdx-enabling-guide/
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"golang.org/x/term"
)

func main() {
	fs := flag.NewFlagSet("ok", flag.ExitOnError)
	output := fs.String("output", "text", "output format (text or json)")
	qgsPort := fs.Uint64("qgs-port", 4050, "vsock port of the TDX Quote Generation Service (0 to check its Unix domain socket instead)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: %s ok [flags]\n\nCheck whether the host is configured correctly for Intel TDX.\n\n", os.Args[0])
		fs.PrintDefaults()
	}

	if len(os.Args) < 2 || os.Args[1] != "ok" {
		fs.Usage()
		os.Exit(2)
	}
	_ = fs.Parse(os.Args[2:]) // ExitOnError: Parse exits on invalid flags.
	if (*output != "text" && *output != "json") || *qgsPort > math.MaxUint16 {
		fs.Usage()
		os.Exit(2)
	}

	results := run(checks(uint32(*qgsPort)), 0)

	var err error
	switch *output {
	case "json":
		err = printJSON(os.Stdout, results)
	default:
		err = printText(os.Stdout, results, term.IsTerminal(int(os.Stdout.Fd())))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	for _, r := range results {
		if r.Status == statusFail {
			os.Exit(1)
		}
	}
}

type status string

const (
	statusPass status = "pass"
	statusFail status = "fail"
	statusSkip status = "skip"
)

type result struct {
	Name      string `json:"name"`
	Status    status `json:"status"`
	Message   string `json:"message,omitempty"`
	Reference string `json:"reference,omitempty"`
	depth     int
}

// check is a single test. Children are only run if their parent passed.
type check struct {
	name     string
	ref      string // link to the documentation of the checked configuration
	run      func() (status, string)
	children []check
}

func run(cs []check, depth int) []result {
	var results []result
	for _, c := range cs {
		st, msg := c.run()
		results = append(results, result{Name: c.name, Status: st, Message: msg, Reference: c.ref, depth: depth})
		if st == statusPass {
			results = append(results, run(c.children, depth+1)...)
		} else {
			results = append(results, skipAll(c.children, depth+1, fmt.Sprintf("%q did not pass", c.name))...)
		}
	}
	return results
}

func skipAll(cs []check, depth int, reason string) []result {
	var results []result
	for _, c := range cs {
		results = append(results, result{Name: c.name, Status: statusSkip, Message: reason, Reference: c.ref, depth: depth})
		results = append(results, skipAll(c.children, depth+1, reason)...)
	}
	return results
}

var statusColors = map[status]string{
	statusPass: "\x1b[32m", // green
	statusFail: "\x1b[31m", // red
	statusSkip: "\x1b[33m", // yellow
}

const colorReset = "\x1b[0m"

func printText(w io.Writer, results []result, color bool) error {
	for _, r := range results {
		label := strings.ToUpper(string(r.Status))
		if color {
			label = statusColors[r.Status] + label + colorReset
		}
		line := fmt.Sprintf("[ %s ] %s- %s", label, strings.Repeat("  ", r.depth), r.Name)
		if r.Message != "" {
			line += ": " + r.Message
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return fmt.Errorf("writing output: %w", err)
		}
		// Only point to the documentation where the user has something to fix.
		if r.Status == statusFail && r.Reference != "" {
			if _, err := fmt.Fprintf(w, "%*s%s  see %s\n", len("[ FAIL ] "), "", strings.Repeat("  ", r.depth), r.Reference); err != nil {
				return fmt.Errorf("writing output: %w", err)
			}
		}
	}
	return nil
}

func printJSON(w io.Writer, results []result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(struct {
		Tests []result `json:"tests"`
	}{Tests: results})
}
