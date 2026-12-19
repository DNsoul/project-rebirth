package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"path/filepath"
	"time"

	"awgrotator/internal/config"
	"awgrotator/internal/deploy"
	"awgrotator/internal/node"
	"awgrotator/internal/remote"
	"awgrotator/internal/splitdns"
	"awgrotator/internal/splitplan"
	"awgrotator/internal/store"
)

// prepareSplit gathers what split routing adds to a deployment, using the
// operator's project for the cache and the rule files.
func prepareSplit(ctx context.Context, root string, logf func(string, ...any)) (*splitplan.Plan, error) {
	return splitplan.Prepare(ctx, splitplan.Sources{
		CacheDir:    store.Dir(root),
		RulesDir:    filepath.Join(root, "rules"),
		CreateRules: true,
	}, logf)
}

// cmdSplitCheck asks the current server's nft whether it accepts the ruleset,
// without applying it. A syntax error found here costs nothing; found during a
// deployment it costs a server.
func cmdSplitCheck(args []string) error {
	fs := flag.NewFlagSet("split-check", flag.ExitOnError)
	host := fs.String("host", "", "адрес сервера (по умолчанию текущий)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	root, err := config.Root()
	if err != nil {
		return err
	}
	st, err := store.Load(root)
	if err != nil {
		return err
	}
	syncIfPossible(root, st)
	addr, known := *host, st.ServerHostKey
	if addr == "" {
		if st.Server.IP == "" {
			return errors.New("сервера нет")
		}
		addr = st.Server.IP
	} else if addr != st.Server.IP {
		known = ""
	}

	nft := &splitdns.NFT{
		Interface: "awg0",
		Range:     netip.MustParsePrefix(node.DefaultStandInRange),
		DNS:       netip.MustParseAddr(node.DefaultDNSAddress),
	}

	signer, err := st.SSHSigner()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cli, err := remote.Dial(ctx, addr, "root", signer, known)
	if err != nil {
		return err
	}
	defer cli.Close()

	if err := checkRuleset(cli, nft.Ruleset()); err != nil {
		return fmt.Errorf("разделение трафика: %w", err)
	}
	fmt.Println("Правила разделения трафика сервер принимает.")
	cfg, err := readNodeConfig(cli)
	if err != nil {
		return err
	}
	if err := checkRuleset(cli, cfg.Ruleset()); err != nil {
		return fmt.Errorf("правила узла: %w", err)
	}
	fmt.Println("Правила узла сервер принимает.")
	return nil
}

// readNodeConfig reads the configuration the server is running with.
func readNodeConfig(cli *remote.Client) (*node.Config, error) {
	raw, err := cli.Run("cat " + deploy.ConfigPath)
	if err != nil {
		return nil, err
	}
	var cfg node.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, fmt.Errorf("конфиг на сервере не читается: %w", err)
	}
	return &cfg, nil
}

// checkRuleset asks the server's nft whether it accepts a script, without
// applying it.
func checkRuleset(cli *remote.Client, script string) error {
	const path = "/root/.awg-check.nft"
	if err := cli.Upload(path, "0600", []byte(script)); err != nil {
		return err
	}
	out, err := cli.Run("nft -c -f " + path + "; code=$?; rm -f " + path + "; exit $code")
	if err != nil {
		return fmt.Errorf("nft на сервере не принимает правила: %w\n%s", err, out)
	}
	return nil
}
