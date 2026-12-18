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
	"math"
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

func tr(base http.RoundTripper, max int64) *limitTransport {
	return &limitTransport{base: base, lim: &Limit{max: max}}
}

func TestLimitTransportPropagatesTransportError(t *testing.T) {
	want := errors.New("boom")
	// The fake also returns a response, so a guard that let the error through
	// would be seen by the assertion below, not by a nil dereference.
	live := &http.Response{ContentLength: 1, Body: io.NopCloser(strings.NewReader("x"))}
	resp, err := tr(fakeRT{resp: live, err: want}, 10).RoundTrip(&http.Request{})
	if !errors.Is(err, want) || resp != nil {
		t.Fatalf("got resp=%v err=%v, want the transport error and no response", resp, err)
	}
}

func TestLimitTransportRefusesAnnouncedOverflowWithoutReading(t *testing.T) {
	body := &countingBody{r: strings.NewReader("0123456789ABCDEF")}
	lt := tr(fakeRT{resp: &http.Response{ContentLength: 16, Body: body}}, 10)
	resp, err := lt.RoundTrip(&http.Request{})
	if !errors.Is(err, ErrResponseTooLarge) || resp != nil {
		t.Fatalf("got resp=%v err=%v, want ErrResponseTooLarge and no response", resp, err)
	}
	if body.reads != 0 || !body.closed {
		t.Fatalf("reads=%d closed=%v, want no read and a closed body", body.reads, body.closed)
	}
	if !errors.Is(lt.lim.Err(), ErrResponseTooLarge) {
		t.Fatal("the overflow must be recorded for Limit.Err")
	}
}

func TestLimitTransportAcceptsAnnouncedLengthAtTheCap(t *testing.T) {
	body := &countingBody{r: strings.NewReader("0123456789")}
	lt := tr(fakeRT{resp: &http.Response{ContentLength: 10, Body: body}}, 10)
	resp, err := lt.RoundTrip(&http.Request{})
	if err != nil {
		t.Fatalf("a body announced at the cap must be accepted: %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("got %q, %v", got, err)
	}
	if lt.lim.Err() != nil {
		t.Fatal("no overflow, yet Err is set")
	}
}

func TestLimitBodyEmptyReadDoesNotTouchTheSource(t *testing.T) {
	src := &countingBody{r: strings.NewReader("abc")}
	b := &limitBody{rc: src, lim: &Limit{max: 10}}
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
		return &limitBody{rc: io.NopCloser(strings.NewReader(s)), lim: &Limit{max: 10}}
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

// The budget is shared: two bodies of 6 bytes do not fit in 10, and once it
// is spent a later response is refused too.
func TestLimitBudgetIsCumulativeAcrossResponses(t *testing.T) {
	l := &Limit{max: 10}
	mk := func() *limitBody {
		return &limitBody{rc: io.NopCloser(strings.NewReader("abcdef")), lim: l}
	}
	if got, err := drain(mk()); err != nil || string(got) != "abcdef" {
		t.Fatalf("first: %q, %v", got, err)
	}
	if _, err := drain(mk()); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("second: err=%v, want ErrResponseTooLarge", err)
	}
	if !errors.Is(l.Err(), ErrResponseTooLarge) {
		t.Fatal("Err must report the overflow")
	}
	// Spent: even one more byte is refused, and the announced length too.
	if _, err := drain(mk()); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("after overflow: err=%v", err)
	}
	lt := &limitTransport{base: fakeRT{resp: &http.Response{ContentLength: 1, Body: io.NopCloser(strings.NewReader("x"))}}, lim: l}
	if _, err := lt.RoundTrip(&http.Request{}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("announced after overflow: err=%v", err)
	}
}

// max = MaxInt64 must not wrap when one byte more than is left is asked for.
func TestLimitBodyMaxInt64DoesNotOverflow(t *testing.T) {
	b := &limitBody{rc: io.NopCloser(strings.NewReader("hello")), lim: &Limit{max: math.MaxInt64}}
	if got, err := drain(b); err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	// Nearly spent: left = MaxInt64 - used is huge, the +1 must not wrap.
	l := &Limit{max: math.MaxInt64}
	l.used.Store(math.MaxInt64 - 3)
	b = &limitBody{rc: io.NopCloser(strings.NewReader("abcdefgh")), lim: l}
	if _, err := drain(b); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err=%v, want ErrResponseTooLarge", err)
	}
}

// LimitResponses wraps in place and replaces, never stacks, its transport.
func TestLimitResponsesIsInPlaceAndIdempotent(t *testing.T) {
	_, c := newFake(t, map[string]string{idA: "s"}, "x")
	pc := c.ProviderClient
	l1 := LimitResponses(c, 5)
	if c.ProviderClient != pc {
		t.Fatal("the ProviderClient must not be copied")
	}
	t1, ok := c.ProviderClient.HTTPClient.Transport.(*limitTransport)
	if !ok || t1.lim != l1 {
		t.Fatalf("transport = %T", c.ProviderClient.HTTPClient.Transport)
	}
	l2 := LimitResponses(c, 7)
	t2 := c.ProviderClient.HTTPClient.Transport.(*limitTransport)
	if t2.lim != l2 || l2.max != 7 {
		t.Fatal("the budget was not replaced")
	}
	if _, stacked := t2.base.(*limitTransport); stacked {
		t.Fatal("transports are stacked")
	}
}
