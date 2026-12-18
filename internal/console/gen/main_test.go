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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T, data string, withTestdata bool) (src, dir string) {
	t.Helper()
	dir = t.TempDir()
	if withTestdata {
		if err := os.Mkdir(filepath.Join(dir, "testdata"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src = filepath.Join(dir, "UnicodeData.txt")
	if err := os.WriteFile(src, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return src, dir
}

const sample = "0041;LATIN CAPITAL LETTER A;Lu;0;L;;;;;N;;;;0061;\n" +
	"0334;COMBINING TILDE OVERLAY;Mn;1;NSM;;;;;N;;;;;\n" +
	"0301;COMBINING ACUTE ACCENT;Mn;230;NSM;;;;;N;;;;;\n" +
	"20EB;COMBINING LONG DOUBLE SOLIDUS OVERLAY;Mn;1;NSM;;;;;N;;;;;\n" +
	"10EFC;ARABIC COMBINING ALEF OVERLAY;Mn;0;NSM;;;;;N;;;;;\n" +
	"16F4F;MIAO SIGN CONSONANT MODIFIER BAR;Mn;0;NSM;;;;;N;;;;;\n" +
	"1234;A LETTER NAMED OVERLAY;Lo;0;L;;;;;N;;;;;\n"

func TestRunWritesExtractAndTable(t *testing.T) {
	src, dir := setup(t, sample, true)
	if err := run(src, dir); err != nil {
		t.Fatal(err)
	}
	ex, err := os.ReadFile(filepath.Join(dir, "testdata", "UnicodeData-overlay.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Join(strings.Split(sample, "\n")[1:4:4], "\n"); strings.Contains(string(ex), "0301;") || strings.Contains(string(ex), "0041;") || !strings.Contains(string(ex), "0334;") || !strings.Contains(string(ex), "20EB;") {
		t.Fatalf("extract = %q (want only ccc=1 lines, e.g. %q)", ex, want)
	}
	tb, err := os.ReadFile(filepath.Join(dir, "overlay_table.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"package console", "var overlayRunes = [...]rune{", "\t0x0334,\n", "\t0x20EB,\n", "\t0x10EFC,\n", "DO NOT EDIT"} {
		if !strings.Contains(string(tb), w) {
			t.Errorf("table lacks %q:\n%s", w, tb)
		}
	}
	if strings.Contains(string(tb), "0x16F4F") || strings.Contains(string(tb), "0x1234") {
		t.Errorf("table holds a mark that is not an overlay, or a non-mark named OVERLAY:\n%s", tb)
	}
	if strings.Contains(string(tb), "0x0301") {
		t.Errorf("table holds a ccc=230 mark:\n%s", tb)
	}
}

func TestRunRefusals(t *testing.T) {
	t.Run("missing source", func(t *testing.T) {
		_, dir := setup(t, "", true)
		err := run(filepath.Join(dir, "absent.txt"), dir)
		if err == nil || strings.Contains(err.Error(), "short line") {
			t.Fatalf("want the read error for a missing source, got %v", err)
		}
	})
	t.Run("short line", func(t *testing.T) {
		src, dir := setup(t, "0041;A;Lu\n", true)
		if err := run(src, dir); err == nil || !strings.Contains(err.Error(), "short line") {
			t.Fatalf("want a short-line error, got %v", err)
		}
	})
	t.Run("four fields is enough", func(t *testing.T) {
		src, dir := setup(t, "0334;X;Mn;1\n", true)
		if err := run(src, dir); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("long line is fine", func(t *testing.T) {
		src, dir := setup(t, "0334;"+strings.Repeat("x", 100000)+";Mn;1\n", true)
		if err := run(src, dir); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("source is a directory", func(t *testing.T) {
		_, dir := setup(t, "", true)
		if run(dir, dir) == nil {
			t.Fatal("no error for a directory source")
		}
	})
	t.Run("no class 1", func(t *testing.T) {
		src, dir := setup(t, "0041;A;Lu;0\n", true)
		if run(src, dir) == nil {
			t.Fatal("no error when nothing is of class 1")
		}
	})
	t.Run("extract not writable", func(t *testing.T) {
		src, dir := setup(t, sample, false)
		if run(src, dir) == nil {
			t.Fatal("no error without a testdata directory")
		}
	})
	t.Run("bad code point", func(t *testing.T) {
		src, dir := setup(t, "ZZZZ;X;Mn;1\n", true)
		if run(src, dir) == nil {
			t.Fatal("no error for a bad code point")
		}
	})
}
