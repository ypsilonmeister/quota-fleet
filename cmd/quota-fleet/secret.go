package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/api"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const secretUsage = `Usage:
  quota-fleet secret allow <fingerprint> --rule <rule> --reason <text> [--url URL]
  quota-fleet secret list [--url URL]
  quota-fleet secret revoke <fingerprint> [--url URL]
The token in QUOTA_FLEET_TOKEN needs the operate scope (docs/28).`

// runSecret manages the allowances of the secret scan through the API.
func runSecret(args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprintln(stderr, secretUsage)
		return 1
	}
	if len(args) == 0 {
		return usage()
	}
	sub, args := args[0], args[1:]
	fingerprint := ""
	if (sub == "allow" || sub == "revoke") && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		fingerprint, args = args[0], args[1:]
	}
	fs, apiURL := newChainFlagSet("secret "+sub, stderr)
	var rule, reason *string
	if sub == "allow" {
		rule = fs.String("rule", "", "rule name shown with the finding")
		reason = fs.String("reason", "", "why this value may pass")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() != 0 {
		return usage()
	}
	switch {
	case sub == "list":
		return newChainClient(*apiURL).do(http.MethodGet, "/secret-allowances", nil, stdout, stderr)
	case sub == "allow" && fingerprint != "":
		body, err := json.Marshal(api.AllowSecretRequest{Fingerprint: fingerprint, Rule: *rule, Reason: *reason})
		if err != nil {
			return usage()
		}
		return newChainClient(*apiURL).do(http.MethodPost, "/secret-allowances", body, stdout, stderr)
	case sub == "revoke" && fingerprint != "":
		return newChainClient(*apiURL).do(http.MethodDelete, "/secret-allowances/"+url.PathEscape(fingerprint), nil, stdout, stderr)
	}
	return usage()
}

// checkDirectSecrets applies the registration scan to `job create --direct`, which does
// not go through the API. Without a readable fleet.yaml the built-in rules apply.
// The returned withhold flag mirrors registrationScan.withhold: it is true unless the
// scan ran cleanly with zero blocked and zero allowed findings.
func checkDirectSecrets(ctx context.Context, st *store.Store, cfg *config.Config, params store.CreateJobParams, stderr io.Writer) (bool, error) {
	mode := cfg.EffectiveSecretScanMode()
	if mode == config.SecretScanOff {
		return true, nil
	}
	res, err := func() (secretscan.Result, error) {
		var res secretscan.Result
		o, err := cfg.SecretScanOptions()
		if err != nil {
			return res, err
		}
		sc, err := st.NewSecretScanner(ctx, o)
		if err != nil {
			return res, err
		}
		allowed, err := st.SecretAllowed(ctx)
		if err != nil {
			return res, err
		}
		body, err := json.Marshal(params)
		if err != nil {
			return res, err
		}
		return sc.Scan(ctx, secretscan.PhaseRegister, allowed, secretscan.JSONInputs(body, params)...)
	}()
	if err != nil {
		if mode == config.SecretScanDryRun {
			fmt.Fprintln(stderr, "WARNING: secret scan (dry_run) could not run")
			return true, nil
		}
		return true, err
	}
	withhold := res.BlockedTotal > 0 || res.AllowedTotal > 0
	if res.BlockedTotal == 0 {
		return withhold, nil
	}
	if mode == config.SecretScanDryRun {
		fmt.Fprintf(stderr, "WARNING: dry_run: %s\n", api.SecretRejectionMessage(res))
		return true, nil
	}
	return true, errors.New(api.SecretRejectionMessage(res))
}
