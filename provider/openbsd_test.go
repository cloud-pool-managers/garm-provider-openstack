//go:build testing

package provider

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cloud-boot/hcl2eval/pkg/hcl2eval"
	"github.com/cloud-boot/hcl2eval/pkg/schema"
	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/cloudbase/garm-provider-openstack/config"
)

var openBSDSum = strings.Repeat("ab", 32)

// decodeGuestInit reads a document the way guest-init does: released hcl2eval
// evaluator and schema.
func decodeGuestInit(t testing.TB, udata []byte) *schema.Config {
	t.Helper()
	require.True(t, strings.HasPrefix(string(udata), "#guest-init\n"), "header")
	var doc schema.Document
	require.NoError(t, hcl2eval.Load(udata, &doc, hcl2eval.Options{Filename: "user-data"}), string(udata))
	ud, err := schema.Build(&doc)
	require.NoError(t, err, string(udata))
	return ud
}

func fileContents(ud *schema.Config) map[string]string {
	ret := map[string]string{}
	for _, f := range ud.WriteFiles {
		ret[f.Path] = string(f.Data)
	}
	return ret
}

func commands(ud *schema.Config) []string {
	ret := make([]string, 0, len(ud.RunCmd))
	for _, c := range ud.RunCmd {
		ret = append(ret, strings.Join(c.Argv, " "))
	}
	return ret
}

func testCA(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<32, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// testWrapper stands for what GARM sends: already rendered, so a "{{" left in it
// comes from a value and must reach the guest unchanged.
const testWrapper = "#!/bin/sh\nURL='http://garm/{{ .CallbackToken }}/{{'\nT='tok.en'\n"

// permissions maps every file of the document to its mode.
func permissions(ud *schema.Config) map[string]uint32 {
	ret := map[string]uint32{}
	for _, f := range ud.WriteFiles {
		ret[f.Path] = f.Perm
	}
	return ret
}

func openBSDExtra(more string) []byte {
	return []byte(`{"runner_install_template":"` + base64.StdEncoding.EncodeToString([]byte(testWrapper)) + `"` + more + `}`)
}

func openBSDConfig() *config.Config {
	return &config.Config{
		DefaultNetworkID: "net",
		OpenBSDRunner: map[string]config.OpenBSDRunner{
			"amd64": {URL: "https://example.org/dl/binary-openbsd-amd64.tar.gz", SHA256: openBSDSum},
		},
	}
}

func openBSDBootstrap() params.BootstrapInstance {
	return params.BootstrapInstance{
		Name:             "runner",
		InstanceToken:    "tok.en",
		OSType:           osOpenBSD,
		OSArch:           params.Amd64,
		CallbackURL:      "http://garm/callback",
		MetadataURL:      "http://garm/metadata",
		JitConfigEnabled: true,
		Flavor:           "f",
		Image:            "i",
		PoolID:           "p",
		ExtraSpecs:       openBSDExtra(""),
		// A Linux tool on offer must never be picked up.
		Tools: []params.RunnerApplicationDownload{{OS: Ptr("linux"), Architecture: Ptr("x64"), DownloadURL: Ptr("https://example.org/linux.tar.gz"), Filename: Ptr("linux.tar.gz")}},
	}
}

func openBSDUserData(t *testing.T, bp params.BootstrapInstance) ([]byte, error) {
	t.Helper()
	spec, err := NewMachineSpec(bp, openBSDConfig(), "controller")
	if err != nil {
		return nil, err
	}
	return spec.ComposeUserData()
}

func TestCheckCertificates(t *testing.T) {
	ca := testCA(t)
	block, _ := pem.Decode(ca)
	require.NotNil(t, block)
	// A certificate under another label is still not a certificate.
	mislabelled := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: block.Bytes})
	assert.ErrorContains(t, checkCertificates(mislabelled), "not a list of PEM certificates")
	assert.NoError(t, checkCertificates(append(append([]byte{}, ca...), ca...)))
}

func TestOpenBSDUserData(t *testing.T) {
	udata, err := openBSDUserData(t, openBSDBootstrap())
	require.NoError(t, err)
	assert.NotContains(t, string(udata), "linux")
	ud := decodeGuestInit(t, udata)
	files := fileContents(ud)
	assert.Equal(t, "https://example.org/dl/binary-openbsd-amd64.tar.gz\n", files["/etc/garm-runner/url"])
	assert.Equal(t, openBSDSum+"\n", files["/etc/garm-runner/sha256"])
	assert.Equal(t, testWrapper, files["/var/db/garm-runner/bootstrap.sh"])
	assert.Equal(t, map[string]uint32{
		"/etc/garm-runner/url":             0o644,
		"/etc/garm-runner/sha256":          0o644,
		"/var/db/garm-runner/bootstrap.sh": 0o700,
	}, permissions(ud))
	for _, f := range ud.WriteFiles {
		if strings.Contains(string(f.Data), "tok.en") {
			assert.Equal(t, uint32(0o700), f.Perm, f.Path)
		}
	}
	assert.Equal(t, []string{"/bin/sh /var/db/garm-runner/bootstrap.sh"}, commands(ud))
	assert.Empty(t, ud.Users, "no account, and so no doas rule, is declared")
}

func TestOpenBSDUserDataExtras(t *testing.T) {
	ca := testCA(t)
	bp := openBSDBootstrap()
	bp.CACertBundle = ca
	pre := base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho ${x} %{y}\n"))
	bp.ExtraSpecs = openBSDExtra(`,"extra_packages":["git","node"],"pre_install_scripts":{"b":"` + pre + `","../../etc/rc.local":"` + pre + `"}`)
	udata, err := openBSDUserData(t, bp)
	require.NoError(t, err)
	ud := decodeGuestInit(t, udata)
	assert.Equal(t, map[string]uint32{
		"/etc/garm-runner/url":               0o644,
		"/etc/garm-runner/sha256":            0o644,
		"/etc/garm-runner/ca.pem":            0o644,
		"/var/db/garm-runner/bootstrap.sh":   0o700,
		"/var/db/garm-runner/pre-install/00": 0o700,
		"/var/db/garm-runner/pre-install/01": 0o700,
	}, permissions(ud))
	marker := fmt.Sprintf("# garm-runner CA %x", sha256.Sum256(ca))
	assert.Equal(t, []string{
		"/bin/sh -c grep -qxF '" + marker + "' /etc/ssl/cert.pem || { echo '" + marker + "'; cat /etc/garm-runner/ca.pem; } >> /etc/ssl/cert.pem",
		"/usr/sbin/pkg_add -I git node",
		"/var/db/garm-runner/pre-install/00",
		"/var/db/garm-runner/pre-install/01",
		"/bin/sh /var/db/garm-runner/bootstrap.sh",
	}, commands(ud))
	files := fileContents(ud)
	assert.Equal(t, string(ca)+"\n", files["/etc/garm-runner/ca.pem"])
	assert.Equal(t, "#!/bin/sh\necho ${x} %{y}\n", files["/var/db/garm-runner/pre-install/00"])
	assert.NotContains(t, files, "/etc/rc.local")
}

// A "{{" in anything an admin sets stays literal: none of it is template text.
func TestOpenBSDBracesStayLiteral(t *testing.T) {
	const brace = "{{ .CallbackToken }}{{"
	wrapper := "#!/bin/sh\nA='" + brace + "'\n{{ template \"none\" }}\n"
	pre := "#!/bin/sh\necho '" + brace + "'\n"
	bp := openBSDBootstrap()
	bp.Name = "runner" + brace
	bp.CallbackURL = "http://garm/" + brace
	bp.MetadataURL = "http://garm/" + brace
	bp.ProxyConfig.HTTPProxy = "http://" + brace
	bp.ProxyConfig.HTTPSProxy = "http://" + brace
	bp.ProxyConfig.NoProxy = brace
	bp.ExtraSpecs = []byte(`{"runner_install_template":"` + base64.StdEncoding.EncodeToString([]byte(wrapper)) +
		`","extra_context":{"wrapper":"other","k":"{{"},"pre_install_scripts":{"{{":"` +
		base64.StdEncoding.EncodeToString([]byte(pre)) + `"}}`)
	url := "https://example.org/" + brace
	name := "a.tar.gz"
	udata, err := composeOpenBSDUserData(bp, params.RunnerApplicationDownload{Filename: &name, DownloadURL: &url, SHA256Checksum: Ptr(openBSDSum)})
	require.NoError(t, err)
	files := fileContents(decodeGuestInit(t, udata))
	assert.Equal(t, wrapper, files["/var/db/garm-runner/bootstrap.sh"])
	assert.Equal(t, pre, files["/var/db/garm-runner/pre-install/00"])
	assert.Equal(t, url+"\n", files["/etc/garm-runner/url"])
}

func TestComposeOpenBSDUserDataReportsRenderFailure(t *testing.T) {
	_, err := composeOpenBSDUserData(openBSDBootstrap(), params.RunnerApplicationDownload{})
	assert.ErrorContains(t, err, "failed to render the install script: missing tools filename")
}

func TestComposeOpenBSDUserDataRefusesBinaryWrapper(t *testing.T) {
	bp := openBSDBootstrap()
	bp.ExtraSpecs = []byte(`{"runner_install_template":"/w=="}`)
	_, err := composeOpenBSDUserData(bp, params.RunnerApplicationDownload{})
	assert.ErrorContains(t, err, "valid UTF-8")
}

// The CA command is run twice by a shell, on stand-ins for the guest's files:
// the bundle is added once, and a new bundle is still added.
func TestOpenBSDCAIsAppendedOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	dir := t.TempDir()
	store, bundle := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(store, []byte("system roots\n"), 0o600))

	for i, ca := range [][]byte{testCA(t), testCA(t)} {
		bp := openBSDBootstrap()
		bp.CACertBundle = ca
		udata, err := openBSDUserData(t, bp)
		require.NoError(t, err)
		argv := decodeGuestInit(t, udata).RunCmd[0].Argv
		require.Equal(t, []string{"/bin/sh", "-c"}, argv[:2])
		script := strings.NewReplacer("/etc/ssl/cert.pem", store, "/etc/garm-runner/ca.pem", bundle).Replace(argv[2])
		require.NoError(t, os.WriteFile(bundle, ca, 0o600))
		for range 2 {
			out, err := exec.Command(argv[0], argv[1], script).CombinedOutput()
			require.NoError(t, err, string(out))
		}
		got, err := os.ReadFile(store)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(got), string(ca)))
		assert.Equal(t, i+1, strings.Count(string(got), "BEGIN CERTIFICATE"))
		assert.True(t, strings.HasPrefix(string(got), "system roots\n"))
	}
}

func TestOpenBSDRefusals(t *testing.T) {
	big := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", guestInitMaxBytes)))
	binary := base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})
	many := make([]string, 0, maxPreInstallScripts+1)
	for i := range maxPreInstallScripts + 1 {
		many = append(many, fmt.Sprintf("%q:%q", fmt.Sprint(i), binary))
	}
	ca := testCA(t)
	for name, tc := range map[string]struct {
		change func(*params.BootstrapInstance)
		want   string
	}{
		"no runner for arch": {func(b *params.BootstrapInstance) { b.OSArch = params.Arm64 }, "need an [openbsd_runner.arm64] section"},
		"too many packages": {func(b *params.BootstrapInstance) {
			b.ExtraSpecs = openBSDExtra(`,"extra_packages":[` + strings.Repeat(`"git",`, maxPackages) + `"git"]`)
		}, "too many extra_packages"},
		"not JIT":        {func(b *params.BootstrapInstance) { b.JitConfigEnabled = false }, "requires JIT"},
		"token":          {func(b *params.BootstrapInstance) { b.InstanceToken = "a\"b" }, "instance token"},
		"newline in URL": {func(b *params.BootstrapInstance) { b.CallbackURL = "http://x\nrm" }, "control characters"},
		"no wrapper":     {func(b *params.BootstrapInstance) { b.ExtraSpecs = nil }, `its log says "failed to get runner install wrapper"`},
		"bad CA":         {func(b *params.BootstrapInstance) { b.CACertBundle = []byte("nonsense") }, "PEM"},
		"data before CA": {func(b *params.BootstrapInstance) { b.CACertBundle = append([]byte("x\n"), ca...) }, "PEM"},
		"broken certificate": {func(b *params.BootstrapInstance) {
			b.CACertBundle = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")})
		}, "invalid certificate"},
		"package is a flag": {func(b *params.BootstrapInstance) { b.ExtraSpecs = openBSDExtra(`,"extra_packages":["-r"]`) }, "invalid package name"},
		"too large": {func(b *params.BootstrapInstance) {
			b.ExtraSpecs = openBSDExtra(`,"pre_install_scripts":{"a":"` + big + `"}`)
		}, "guest-init accepts"},
		"binary script": {func(b *params.BootstrapInstance) {
			b.ExtraSpecs = openBSDExtra(`,"pre_install_scripts":{"a":"` + binary + `"}`)
		}, "UTF-8"},
		"too many scripts": {func(b *params.BootstrapInstance) {
			b.ExtraSpecs = openBSDExtra(`,"pre_install_scripts":{` + strings.Join(many, ",") + `}`)
		}, "too many"},
		"offline hostname": {func(b *params.BootstrapInstance) {
			b.ExtraSpecs = openBSDExtra(`,"offline_hostname":true,"boot_from_volume":true,"boot_source_snapshot_id":"8b0a1f7e-2a4c-4f2b-9c2e-1d7f3a9b6c10"`)
		}, "only for Windows"},
	} {
		t.Run(name, func(t *testing.T) {
			bp := openBSDBootstrap()
			tc.change(&bp)
			_, err := openBSDUserData(t, bp)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

// NewMachineSpec parses the extra specs first; composing checks them again.
func TestComposeOpenBSDUserDataRefusesBadExtraSpecs(t *testing.T) {
	bp := openBSDBootstrap()
	bp.ExtraSpecs = []byte("nonsense")
	_, err := composeOpenBSDUserData(bp, params.RunnerApplicationDownload{})
	assert.ErrorContains(t, err, "failed to read extra specs")
}

func TestOpenBSDToolsAreRevalidated(t *testing.T) {
	cfg := openBSDConfig()
	cfg.OpenBSDRunner["amd64"] = config.OpenBSDRunner{URL: "https://example.org/a.tar.gz"}
	_, err := openBSDTools(cfg, params.Amd64)
	assert.ErrorContains(t, err, "sha256")
}

func TestRenderGuestInitRefusesInvalidUTF8Argument(t *testing.T) {
	_, err := renderGuestInit(nil, [][]string{{"\xff"}})
	assert.ErrorContains(t, err, "UTF-8")
}

// checkRoundTrip renders hostile values and reads them back with guest-init's
// evaluator: nothing may be interpreted or escape its string.
func checkRoundTrip(t *testing.T, value string) {
	t.Helper()
	udata, err := renderGuestInit(
		[]guestInitFile{{path: "/etc/x", content: value, permissions: "0600"}},
		[][]string{{"/bin/echo", value}},
	)
	if !utf8.ValidString(value) || len(value) > guestInitMaxBytes/20 {
		return
	}
	require.NoError(t, err)
	if strings.ContainsRune(value, 0) {
		return // an argv cannot carry NUL: guest-init may refuse it
	}
	// HCL strings are NFC normalised, by the writer and by the reader alike.
	want := cty.StringVal(value).AsString()
	ud := decodeGuestInit(t, udata)
	require.Len(t, ud.WriteFiles, 1)
	assert.Equal(t, want, string(ud.WriteFiles[0].Data))
	require.Len(t, ud.RunCmd, 1)
	assert.Equal(t, []string{"/bin/echo", want}, ud.RunCmd[0].Argv)
}

var hostileValues = []string{
	"", `"`, `\`, "a\nb\r\tc", "${path}", "$${x}", "$$${x}", "%{ if true }x%{ endif }", "%%{y}",
	"\"\nrun = [[\"/bin/sh\"]]\n", "\"}\nfile \"/etc/passwd\" {\n", "<<EOT\nx\nEOT\n", "$", "%", "{", "}", "a$", "é e\u0301 \u2028 \x07 \x7f \U0001F600",
}

func TestOpenBSDInjection(t *testing.T) {
	for _, v := range hostileValues {
		t.Run(fmt.Sprintf("%q", v), func(t *testing.T) { checkRoundTrip(t, v) })
	}
}

func FuzzGuestInit(f *testing.F) {
	for _, v := range hostileValues {
		f.Add(v)
	}
	f.Fuzz(checkRoundTrip)
}
