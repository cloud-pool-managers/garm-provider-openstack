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

package main

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	cases := []struct {
		name, cloud, server string
		lines               int
		want                string // substring of the error, "" for none
	}{
		{"ok", "c", "garm-win-1", 200, ""},
		{"max", "c", "garm-win-1", 2000, ""},
		{"no cloud", "", "garm-win-1", 200, "--cloud"},
		{"no name", "c", "", 200, "empty"},
		{"bad name", "c", "a;b", 200, "characters"},
		{"zero lines", "c", "s", 0, "lines"},
		{"too many lines", "c", "s", 2001, "lines"},
	}
	for _, tc := range cases {
		err := check(tc.cloud, tc.server, tc.lines)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err=%v, want %q", tc.name, err, tc.want)
		}
	}
}
