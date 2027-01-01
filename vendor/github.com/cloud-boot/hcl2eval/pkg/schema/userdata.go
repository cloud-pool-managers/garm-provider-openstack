package schema

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Caps bound what a document may ask for.
const (
	MaxInput     = 65535
	MaxFiles     = 64
	MaxFileBytes = 1 << 20
	MaxCommands  = 256
	MaxUsers     = 32
	MaxKeys      = 64
	MaxArgs      = 1024
)

// Config is a decoded and validated user-data document: what guest-init applies
// to the machine on first boot.
type Config struct {
	Hostname   string
	Users      []User
	WriteFiles []WriteFile
	RunCmd     []Command
}

// User names an account and the keys to authorise for it. Unless Create is set
// the account must already exist and only its keys are touched.
type User struct {
	Name              string
	SSHAuthorizedKeys []string
	// Create asks for the account to be created when it is missing.
	Create bool
	// Groups are secondary groups the account must belong to.
	Groups []string
	// Shell is the login shell of a created account; "" is the system default.
	Shell string
	// Doas is DoasNopass or "" for no rule.
	Doas string
}

// WriteFile is one file to create.
type WriteFile struct {
	Path string
	Data []byte
	Perm uint32
}

// Command is one argv, executed directly (no shell).
type Command struct {
	Argv []string
}

// UserBlock is the `user "name" { ... }` block.
type UserBlock struct {
	Name   string   `hcl:"name,label"`
	Keys   []string `hcl:"ssh_authorized_keys,optional"`
	Create bool     `hcl:"create,optional"`
	Groups []string `hcl:"groups,optional"`
	Shell  *string  `hcl:"shell,optional"`
	Doas   *string  `hcl:"doas,optional"`
}

// FileBlock is the `file "/path" { ... }` block.
type FileBlock struct {
	Path        string  `hcl:"path,label"`
	Content     string  `hcl:"content"`
	Permissions *string `hcl:"permissions,optional"`
}

// Document is the decoded form of the user-data: the target to give to
// hcl2eval.Load (the locals blocks are handled by the evaluator). Build turns it
// into a validated Config.
//
//	hostname = "web"
//	user "openbsd" { ssh_authorized_keys = ["ssh-ed25519 AAAA... me@host"] }
//	file "/etc/motd" { content = "hi", permissions = "0644" }
//	run = [["syspatch"], ["reboot"]]
type Document struct {
	Hostname *string     `hcl:"hostname,optional"`
	Users    []UserBlock `hcl:"user,block"`
	Files    []FileBlock `hcl:"file,block"`
	Run      [][]string  `hcl:"run,optional"`
}

// Document is the inverse of Build, for a result that crossed a trust boundary
// and must go through the same checks again.
func (c *Config) Document() *Document {
	var d Document
	if c.Hostname != "" {
		d.Hostname = &c.Hostname
	}
	for _, u := range c.Users {
		d.Users = append(d.Users, u.block())
	}
	for _, f := range c.WriteFiles {
		p := strconv.FormatUint(uint64(f.Perm), 8)
		d.Files = append(d.Files, FileBlock{Path: f.Path, Content: string(f.Data), Permissions: &p})
	}
	for _, r := range c.RunCmd {
		d.Run = append(d.Run, r.Argv)
	}
	return &d
}

// Build validates d and returns the Config it describes.
func Build(d *Document) (*Config, error) {
	var c Config
	if d.Hostname != nil {
		c.Hostname = *d.Hostname
		if err := ValidHostname(c.Hostname); err != nil {
			return nil, fmt.Errorf("hostname: %w", err)
		}
	}
	if len(d.Users) > MaxUsers {
		return nil, fmt.Errorf("user: more than %d", MaxUsers)
	}
	seen := map[string]bool{}
	for _, u := range d.Users {
		if seen[u.Name] {
			return nil, fmt.Errorf("user %q: defined twice", u.Name)
		}
		seen[u.Name] = true
		user, err := newUser(u)
		if err != nil {
			return nil, fmt.Errorf("user %q: %w", u.Name, err)
		}
		c.Users = append(c.Users, user)
	}
	if len(d.Files) > MaxFiles {
		return nil, fmt.Errorf("file: more than %d", MaxFiles)
	}
	seen = map[string]bool{}
	for _, f := range d.Files {
		if seen[f.Path] {
			return nil, fmt.Errorf("file %q: defined twice", f.Path)
		}
		seen[f.Path] = true
		w, err := newWriteFile(f)
		if err != nil {
			return nil, fmt.Errorf("file %q: %w", f.Path, err)
		}
		c.WriteFiles = append(c.WriteFiles, w)
	}
	if len(d.Run) > MaxCommands {
		return nil, fmt.Errorf("run: more than %d commands", MaxCommands)
	}
	for i, argv := range d.Run {
		if len(argv) == 0 || len(argv) > MaxArgs {
			return nil, fmt.Errorf("run[%d]: want 1..%d arguments, got %d", i, MaxArgs, len(argv))
		}
		if argv[0] == "" {
			return nil, fmt.Errorf("run[%d]: empty program name", i)
		}
		c.RunCmd = append(c.RunCmd, Command{Argv: argv})
	}
	return &c, nil
}

func newWriteFile(f FileBlock) (WriteFile, error) {
	w := WriteFile{Path: f.Path, Data: []byte(f.Content), Perm: 0o644}
	if f.Path == "" || f.Path[0] != '/' {
		return w, errors.New("path must be absolute")
	}
	if strings.ContainsRune(f.Path, 0) {
		return w, errors.New("path contains a NUL byte")
	}
	for _, e := range strings.Split(f.Path, "/") {
		if e == ".." {
			return w, errors.New("path contains ..")
		}
	}
	if len(w.Data) > MaxFileBytes {
		return w, fmt.Errorf("content exceeds the %d byte cap", MaxFileBytes)
	}
	if f.Permissions != nil {
		p, err := strconv.ParseUint(*f.Permissions, 8, 32)
		if err != nil || p > 0o777 {
			return w, fmt.Errorf("permissions %q: want octal 0000-0777", *f.Permissions)
		}
		w.Perm = uint32(p)
	}
	return w, nil
}

// ValidHostname checks RFC 1123 labels, at most 253 bytes overall.
func ValidHostname(h string) error {
	if h == "" || len(h) > 253 {
		return fmt.Errorf("bad length %d", len(h))
	}
	for _, l := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("bad label in %q", h)
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return fmt.Errorf("bad character %q in %q", r, h)
			}
		}
	}
	return nil
}

// ValidUserName accepts the portable user name set. "." and ".." are refused:
// they name directories, not accounts.
func ValidUserName(n string) bool {
	if n == "" || n == "." || n == ".." || len(n) > 32 || n[0] == '-' {
		return false
	}
	for _, r := range n {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

var keyTypes = map[string]bool{
	"ssh-ed25519": true, "ssh-rsa": true, "ssh-dss": true,
	"ecdsa-sha2-nistp256": true, "ecdsa-sha2-nistp384": true, "ecdsa-sha2-nistp521": true,
	"sk-ssh-ed25519@openssh.com": true, "sk-ecdsa-sha2-nistp256@openssh.com": true,
}

// ValidKey accepts exactly one authorized_keys line made of a known key type, a
// base64 blob and an optional comment. Options (command=, from=) are refused:
// a key that arrives from metadata must grant a plain login, nothing more, and
// a newline must not smuggle in a second line.
func ValidKey(k string) error {
	if len(k) > 16384 {
		return errors.New("key too long")
	}
	for _, r := range k {
		if r < 0x20 || r == 0x7f {
			return errors.New("key holds a control character")
		}
	}
	f := strings.Fields(k)
	if len(f) < 2 {
		return errors.New("key needs a type and a blob")
	}
	if !keyTypes[f[0]] {
		return fmt.Errorf("unsupported key type %q", f[0])
	}
	if _, err := base64.StdEncoding.DecodeString(f[1]); err != nil {
		return fmt.Errorf("key blob is not base64: %w", err)
	}
	return nil
}
