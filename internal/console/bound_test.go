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

package console

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type countingBody struct {
	r      io.Reader
	reads  int
	closed bool
}

func (c *countingBody) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func (c *countingBody) Close() error { c.closed = true; return nil }

type fakeRT struct {
	resp *http.Response
	err  error
}

func (f fakeRT) RoundTrip(*http.Request) (*http.Response, error) { return f.resp, f.err }

func TestLimitTransportPropagatesTransportError(t *testing.T) {
	want := errors.New("boom")
	// The fake also returns a response, so a guard that let the error through
	// would be seen by the assertion below, not by a nil dereference.
	live := &http.Response{ContentLength: 1, Body: io.NopCloser(strings.NewReader("x"))}
	resp, err := limitTransport{base: fakeRT{resp: live, err: want}, max: 10}.RoundTrip(&http.Request{})
	if !errors.Is(err, want) || resp != nil {
		t.Fatalf("got resp=%v err=%v, want the transport error and no response", resp, err)
	}
}

func TestLimitTransportRefusesAnnouncedOverflowWithoutReading(t *testing.T) {
	body := &countingBody{r: strings.NewReader("0123456789ABCDEF")}
	rt := limitTransport{base: fakeRT{resp: &http.Response{ContentLength: 16, Body: body}}, max: 10}
	resp, err := rt.RoundTrip(&http.Request{})
	if !errors.Is(err, ErrResponseTooLarge) || resp != nil {
		t.Fatalf("got resp=%v err=%v, want ErrResponseTooLarge and no response", resp, err)
	}
	if body.reads != 0 || !body.closed {
		t.Fatalf("reads=%d closed=%v, want no read and a closed body", body.reads, body.closed)
	}
}

func TestLimitTransportAcceptsAnnouncedLengthAtTheCap(t *testing.T) {
	body := &countingBody{r: strings.NewReader("0123456789")}
	rt := limitTransport{base: fakeRT{resp: &http.Response{ContentLength: 10, Body: body}}, max: 10}
	resp, err := rt.RoundTrip(&http.Request{})
	if err != nil {
		t.Fatalf("a body announced at the cap must be accepted: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestLimitBodyEmptyReadDoesNotTouchTheSource(t *testing.T) {
	src := &countingBody{r: strings.NewReader("abc")}
	b := &limitBody{rc: src, left: 10, max: 10}
	n, err := b.Read(nil)
	if n != 0 || err != nil || src.reads != 0 {
		t.Fatalf("n=%d err=%v reads=%d, want 0, nil, 0", n, err, src.reads)
	}
}

// drain reads b with a bounded number of calls, so a regression cannot hang.
func drain(b io.Reader) ([]byte, error) {
	var out bytes.Buffer
	buf := make([]byte, 4)
	for i := 0; i < 1000; i++ {
		n, err := b.Read(buf)
		out.Write(buf[:n])
		if err == io.EOF {
			return out.Bytes(), nil
		}
		if err != nil {
			return out.Bytes(), err
		}
	}
	return out.Bytes(), errors.New("no EOF and no error after 1000 reads")
}

func TestLimitBodyBoundary(t *testing.T) {
	mk := func(s string) *limitBody {
		return &limitBody{rc: io.NopCloser(strings.NewReader(s)), left: 10, max: 10}
	}
	got, err := drain(mk("0123456789"))
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("exactly at the cap: got %q, %v", got, err)
	}
	if _, err := drain(mk("0123456789A")); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("one byte over the cap: err=%v, want ErrResponseTooLarge", err)
	}
	if _, err := drain(mk("0123456789ABCDEFGHIJ")); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("well over the cap: err=%v, want ErrResponseTooLarge", err)
	}
}
