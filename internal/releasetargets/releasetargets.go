// Copyright 2026 cloud-pool-managers
//
//    Licensed under the Apache License, Version 2.0 (the "License"); you may
//    not use this file except in compliance with the License. You may obtain
//    a copy of the License at
//
//         http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS, WITHOUT
//    WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
//    License for the specific language governing permissions and limitations
//    under the License.

// Package releasetargets reads the GOOS/GOARCH pairs the release script builds,
// so CI compiles exactly the platforms that ship. A lane list chosen by hand
// is how a Windows-only build break went unseen.
package releasetargets

import (
	"errors"
	"fmt"
	"regexp"
)

// Target is one GOOS/GOARCH pair the release builds.
type Target struct {
	GOOS, GOARCH string
}

func (t Target) String() string { return t.GOOS + "/" + t.GOARCH }

var pair = regexp.MustCompile(`\bGOOS=([a-z0-9]+)\s+GOARCH=([a-z0-9]+)\b`)

// Parse returns the distinct pairs of script, in order of appearance. A script
// that names none is an error: finding nothing must not read as a pass.
func Parse(script string) ([]Target, error) {
	var out []Target
	seen := map[Target]bool{}
	for _, m := range pair.FindAllStringSubmatch(script, -1) {
		t := Target{GOOS: m[1], GOARCH: m[2]}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("releasetargets: no GOOS=... GOARCH=... pair found in the release script")
	}
	return out, nil
}

// Commands returns the go invocations that must succeed for t. Cross builds
// run without cgo: the check is about Go source, not about a C toolchain.
func Commands(t Target) [][]string {
	return [][]string{
		{"go", "build", "-mod=vendor", "./..."},
		{"go", "vet", "-mod=vendor", "-tags", "testing", "./..."},
	}
}

// Env returns the environment additions for t.
func Env(t Target) []string {
	return []string{"GOOS=" + t.GOOS, "GOARCH=" + t.GOARCH, "CGO_ENABLED=0"}
}

// Describe names a failing step.
func Describe(t Target, cmd []string) string {
	return fmt.Sprintf("%s: %v", t, cmd)
}
