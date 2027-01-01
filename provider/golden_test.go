package provider

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudbase/garm-provider-common/params"
	"github.com/stretchr/testify/require"
)

var updateGolden = flag.Bool("update", false, "rewrite the golden files")

// TestLinuxWindowsUserDataGolden pins the Linux and Windows user data. The
// golden files were generated before OpenBSD support was added, so any byte of
// difference is a regression for those platforms.
func TestLinuxWindowsUserDataGolden(t *testing.T) {
	cases := map[string]*machineSpec{}
	for _, osType := range []params.OSType{params.Linux, params.Windows} {
		cases[string(osType)] = secretBootstrap(osType, true)

		debug := secretBootstrap(osType, true)
		debug.BootstrapParams.UserDataOptions.EnableBootDebug = true
		debug.DisableUpdates = true
		debug.ExtraPackages = []string{"jq"}
		cases[string(osType)+"_options"] = debug

		own := secretBootstrap(osType, true)
		// base64 of "#!/bin/sh\necho {{ .CallbackURL }}\n"
		own.BootstrapParams.ExtraSpecs = []byte(`{"runner_install_template":"IyEvYmluL3NoCmVjaG8ge3sgLkNhbGxiYWNrVVJMIH19Cg=="}`)
		cases[string(osType)+"_own_template"] = own
	}
	for name, spec := range cases {
		got, err := spec.ComposeUserData()
		require.NoError(t, err, name)
		path := filepath.Join("testdata", "golden", name+".golden")
		if *updateGolden {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, got, 0o644))
		}
		want, err := os.ReadFile(path)
		require.NoError(t, err)
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from its golden file", name)
		}
	}
}
