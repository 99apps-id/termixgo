package museidentity

import (
	"fmt"
	"runtime"
)

// CLIVersion and BuildHash are the Muse Code release the identity presents.
// They come from the installed CLI, never from memory: `muse --version` prints
// "Muse Code 1.4.25 (1.4.25-R9361.1)", and the 40-hex build id sits in the
// binary as "-V<build>public<version>". A `muse exec` request captured on a
// local endpoint carried both in its User-Agent:
//
//	muse-build/1.4.25 (non-interactive; windows-x86_64; build 277a7fe7...)
//
// The two are one pair: change them together when the CLI updates.
const (
	CLIVersion = "1.4.25"
	BuildHash  = "277a7fe7b7a0138f86e86ee242b96cdde25dfe2b"
)

// UserAgent returns the official Muse build identity for the current platform:
// the CLI version, the run mode, the host platform and the build id.
func UserAgent() string {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x86_64"
	}
	return fmt.Sprintf("muse-build/%s (non-interactive; %s-%s; build %s)", CLIVersion, runtime.GOOS, arch, BuildHash)
}
