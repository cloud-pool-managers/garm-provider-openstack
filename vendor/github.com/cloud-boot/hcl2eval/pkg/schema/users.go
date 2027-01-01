package schema

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// Bounds on the account attributes of a user block.
const (
	// MaxGroups is the number of secondary groups one user may name. It is the
	// historical NGROUPS_MAX of the BSDs; a system with a lower limit refuses
	// more in its own code.
	MaxGroups = 16
	// MaxShell is the longest shell path.
	MaxShell = 255
)

// The values of the doas attribute. There is deliberately no free-form rule
// text: a rule that arrives from metadata is one of these or nothing.
const (
	DoasNone   = "none"
	DoasNopass = "nopass"
)

// newUser validates one user block and returns the User it describes.
func newUser(u UserBlock) (User, error) {
	out := User{Name: u.Name, SSHAuthorizedKeys: u.Keys}
	if !ValidUserName(u.Name) {
		return out, errors.New("bad name")
	}
	if len(u.Keys) > MaxKeys {
		return out, fmt.Errorf("more than %d keys", MaxKeys)
	}
	for j, k := range u.Keys {
		if err := ValidKey(k); err != nil {
			return out, fmt.Errorf("ssh_authorized_keys[%d]: %w", j, err)
		}
	}
	if !u.Create {
		// Without create the block only authorises keys for an account that
		// somebody else manages. Accepting the other attributes there would
		// either ignore them in silence or change an account on the strength of
		// a name that may be a typing mistake.
		if u.Groups != nil || u.Shell != nil || u.Doas != nil {
			return out, errors.New("groups, shell and doas need create = true")
		}
		return out, nil
	}
	out.Create = true
	if u.Name == "root" {
		return out, errors.New("root cannot be created or changed")
	}
	if strings.Trim(u.Name, "0123456789") == "" {
		return out, errors.New("a name made of digits reads as a user id")
	}
	if len(u.Groups) > MaxGroups {
		return out, fmt.Errorf("more than %d groups", MaxGroups)
	}
	seen := map[string]bool{}
	for _, g := range u.Groups {
		if !ValidUserName(g) {
			return out, fmt.Errorf("groups: bad name %q", g)
		}
		if seen[g] {
			return out, fmt.Errorf("groups: %q listed twice", g)
		}
		seen[g] = true
	}
	out.Groups = u.Groups
	if u.Shell != nil {
		if err := ValidShell(*u.Shell); err != nil {
			return out, fmt.Errorf("shell: %w", err)
		}
		out.Shell = *u.Shell
	}
	if u.Doas != nil {
		switch *u.Doas {
		case DoasNone:
		case DoasNopass:
			out.Doas = DoasNopass
		default:
			return out, fmt.Errorf("doas %q: want %q or %q", *u.Doas, DoasNone, DoasNopass)
		}
	}
	return out, nil
}

// ValidShell accepts a clean absolute path of printable ASCII without space or
// colon, the field separator of the password file.
func ValidShell(s string) error {
	if len(s) > MaxShell {
		return fmt.Errorf("longer than %d bytes", MaxShell)
	}
	for _, r := range s {
		if r <= ' ' || r > '~' || r == ':' {
			return fmt.Errorf("bad character %q", r)
		}
	}
	if !path.IsAbs(s) || path.Clean(s) != s || s == "/" {
		return fmt.Errorf("%q is not a clean absolute path", s)
	}
	return nil
}

// block is the inverse of newUser.
func (u User) block() UserBlock {
	b := UserBlock{Name: u.Name, Keys: u.SSHAuthorizedKeys, Create: u.Create, Groups: u.Groups}
	if u.Shell != "" {
		b.Shell = &u.Shell
	}
	if u.Doas != "" {
		b.Doas = &u.Doas
	}
	return b
}
