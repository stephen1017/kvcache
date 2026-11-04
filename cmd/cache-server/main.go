// Command cache-server runs the in-memory cache HTTP service.
//
// Configuration is read from flags; every flag can also be set through an
// environment variable named CACHE_<FLAG> (upper case, dashes replaced by
// underscores), e.g. CACHE_TTL=10m. Explicit flags take precedence.
//
// Files in this package:
//
//	main.go    entry point
//	config.go  flags, CACHE_* environment variables and validation
//	server.go  wiring, listeners and graceful shutdown
//	admin.go   admin endpoints: health, readiness, metrics, expvar, pprof
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// main runs the server and exits non-zero on failure.
func main() {
	cfg, err := parseConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		err = run(cfg)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cache-server:", err)
		os.Exit(1)
	}
}
