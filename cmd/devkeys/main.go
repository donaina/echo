// Command devkeys writes the development key pairs the platform signs with:
// the auth service's token signing key (published under secrets/jwt, which is
// what JWKS advertises), and a caller key for each service that calls another
// (whose public halves go to secrets/trust, which callees read). It refuses to
// overwrite an existing key, so running it twice is safe.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/donaina/echo/internal/platform/keys"
)

func main() {
	dir := flag.String("dir", "secrets", "directory to write keys under")
	flag.Parse()

	// trust marks a caller key, whose public half every callee must be able
	// to read. The token signing key is published only by JWKS, never to the
	// caller trust set.
	plan := []struct {
		path  string
		trust bool
	}{
		{filepath.Join(*dir, "jwt", "auth.pem"), false},
		{filepath.Join(*dir, "caller", "gateway.pem"), true},
		{filepath.Join(*dir, "caller", "transfer.pem"), true},
		{filepath.Join(*dir, "caller", "notification.pem"), true},
		{filepath.Join(*dir, "caller", "recon.pem"), true},
	}
	for _, p := range plan {
		// An existing private key is kept: rotating dev keys would invalidate
		// every token and caller assertion already issued.
		pair, err := keys.LoadPrivate(p.path)
		if err != nil {
			pair, err = keys.Generate(p.path)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "devkeys:", err)
			os.Exit(1)
		}
		if p.trust {
			// Every caller's public half is published to the trust directory
			// the callee reads.
			pubPath := filepath.Join(*dir, "trust", filepath.Base(p.path)+".pub.pem")
			if err := os.MkdirAll(filepath.Dir(pubPath), 0o755); err != nil {
				fmt.Fprintln(os.Stderr, "devkeys:", err)
				os.Exit(1)
			}
			if err := keys.WritePublic(pubPath, pair.Public); err != nil {
				fmt.Fprintln(os.Stderr, "devkeys:", err)
				os.Exit(1)
			}
		}
		fmt.Printf("%-28s kid %s\n", p.path, pair.KID())
	}
}
