//    Copyright 2026 Cloud Pool Managers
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

package main

import (
	"errors"
	"testing"
)

func seamHome(t *testing.T, h string, err error) {
	t.Helper()
	old := homeDir
	homeDir = func() (string, error) { return h, err }
	t.Cleanup(func() { homeDir = old })
}

func TestExpandTilde(t *testing.T) {
	seamHome(t, "/h", nil)
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"/etc/ca.pem", "/etc/ca.pem"},
		{"rel/ca.pem", "rel/ca.pem"},
		{"~", "/h"},
		{"~/ca.pem", "/h/ca.pem"},
		{"~/a/b.pem", "/h/a/b.pem"},
		{"~other/ca.pem", "~other/ca.pem"},
	} {
		got, ok := expandTilde(c.in)
		if !ok || got != c.want {
			t.Errorf("expandTilde(%q) = %q, %v; want %q, true", c.in, got, ok, c.want)
		}
	}
}

func TestExpandTildeWithoutAHomeReportsFailure(t *testing.T) {
	seamHome(t, "", errors.New("no user"))
	got, ok := expandTilde("~/ca.pem")
	if ok || got != "~/ca.pem" {
		t.Fatalf("got %q, %v; want the path unchanged and ok=false", got, ok)
	}
	// A path without "~" needs no home, so it never fails.
	if got, ok := expandTilde("/x"); !ok || got != "/x" {
		t.Fatalf("got %q, %v; want /x, true", got, ok)
	}
}

// With no home to resolve "~", the file cannot be shown absent: it is left to
// clientconfig, never reported missing.
func TestAbsentWithoutAHomeIsFalse(t *testing.T) {
	seamHome(t, "", errors.New("no user"))
	if absent("~/definitely-not-there.pem") {
		t.Fatal("absent() = true; want false when the home directory is unknown")
	}
}
