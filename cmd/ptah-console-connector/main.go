// Command ptah-console-connector connects one private API server to a
// console over an outbound transport that carries end-to-end TLS.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/stokaro/ptah-console/internal/connector"
)

func main() {
	var options connector.Options
	var issue bool
	flag.BoolVar(&issue, "issue-credential", false, "generate a connector credential and its SHA-256 verifier")
	flag.StringVar(&options.ConsoleURL, "console", "", "the console's public HTTPS origin")
	flag.StringVar(&options.ConsoleCA, "console-ca", "", "PEM file for the console's CA")
	flag.StringVar(&options.TargetID, "target", "", "the target ID in the console configuration")
	flag.StringVar(&options.APIAddress, "api", "", "the one API server the connector dials, as host:port")
	flag.StringVar(&options.Credential, "credential", "", "the file holding the connector credential")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if issue {
		secret, verifier, err := connector.IssueCredential()
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(map[string]string{"credential": secret, "credentialSHA256": verifier})
		}
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if options.ConsoleURL == "" || options.ConsoleCA == "" || options.TargetID == "" || options.APIAddress == "" || options.Credential == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	options.Logger = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	err := connector.Run(ctx, options)
	stop()
	if err != nil {
		options.Logger.Error("the connector stopped", "error", err)
		os.Exit(1)
	}
}
