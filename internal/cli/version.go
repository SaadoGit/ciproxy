package cli

// Version is the release tag this binary was built from. `make dist` stamps it:
//
//	-ldflags "-X github.com/SaadoGit/ciproxy/internal/cli.Version=v0.1.0"
//
// A build without the flag is "dev". `ciproxy version`, the version a worker
// reports to the hub and the release pinned by `init --stub` all read it.
var Version = "dev"
