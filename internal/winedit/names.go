// Package winedit rewrites the computer name of a not yet booted Windows disk.
//
// The disk is a GPT disk whose Windows partition is NTFS. The names live in
// the SYSTEM registry hive, which the editor locates through the NTFS extent
// map and edits in place, writing nothing outside that file's own clusters.
package winedit

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// MaxHostname is the longest DNS label, the bound of the Tcpip Hostname
	// values.
	MaxHostname = 63
	// MaxNetBIOS is the longest NetBIOS computer name (the 16th byte of a
	// NetBIOS name is the service suffix).
	MaxNetBIOS = 15
)

// Hostname validates a runner name and returns its Tcpip form: lower case,
// one DNS label of letters, digits and hyphens, at most 63 characters, not
// starting or ending with a hyphen.
func Hostname(name string) (string, error) {
	// ASCII is checked on the original bytes: lower-casing first would map
	// U+212A (Kelvin sign) to "k" and let it through.
	for i := 0; i < len(name); i++ {
		if name[i] >= 0x80 {
			return "", fmt.Errorf("the runner name %q holds a non-ASCII character, a host name takes letters, digits and hyphens only", name)
		}
	}
	h := strings.ToLower(name)
	switch {
	case h == "":
		return "", errors.New("the runner name is empty")
	case len(h) > MaxHostname:
		return "", fmt.Errorf("the runner name has %d characters, a host name takes at most %d", len(h), MaxHostname)
	case h[0] == '-' || h[len(h)-1] == '-':
		return "", fmt.Errorf("the runner name %q starts or ends with a hyphen", name)
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' {
			continue
		}
		return "", fmt.Errorf("the runner name %q holds %q, a host name takes letters, digits and hyphens only", name, string(rune(c)))
	}
	return h, nil
}

// NetBIOS derives the Windows computer name from a validated host name: the
// LAST 15 characters when it is longer than 15, upper case, with a leading
// hyphen or dot removed. GARM names end in the random part, so the tail is
// what keeps two runners apart; the head ("garm-...") is common to all.
// A name made of digits only is refused, Windows does not accept one.
func NetBIOS(host string) (string, error) {
	h, err := Hostname(host)
	if err != nil {
		return "", err
	}
	return netbiosOf(h)
}

// netbiosOf is NetBIOS for a host name Hostname has already validated: it ends
// in a letter or a digit, so the cut tail is never empty.
func netbiosOf(h string) (string, error) {
	if len(h) > MaxNetBIOS {
		h = h[len(h)-MaxNetBIOS:]
	}
	h = strings.ToUpper(strings.TrimLeft(h, "-."))
	if strings.Trim(h, "0123456789") == "" {
		return "", fmt.Errorf("the NetBIOS name %q is made of digits only, Windows refuses it", h)
	}
	return h, nil
}
