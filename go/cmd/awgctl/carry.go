package main

import (
	"context"
	"time"

	"golang.org/x/crypto/ssh"

	"awgrotator/internal/deploy"
	"awgrotator/internal/enroll"
	"awgrotator/internal/fleet"
	"awgrotator/internal/node"
	"awgrotator/internal/remote"
	"awgrotator/internal/splitdns"
	traffic "awgrotator/internal/usage"
)

// carriedFile is something a server knows that the next one should know too. A
// server that builds its own replacement hands these on itself (see
// lifecycle.Engine); "up" builds one from here, so it has to fetch them.
type carriedFile struct {
	what, path, mode string
	check            func(raw []byte) error
}

func carriedFiles() []carriedFile {
	return []carriedFile{
		{"список устройств", enroll.DefaultRegistryPath, "0600", func(raw []byte) error {
			pool, err := enroll.NewPool(fleet.Subnet, 2, 249)
			if err == nil {
				_, err = enroll.ParseRegistry(raw, pool)
			}
			return err
		}},
		{"заявки и отказы", enroll.DefaultAccessPath, "0600", func(raw []byte) error {
			_, _, err := enroll.ParseAccess(raw)
			return err
		}},
		{"сайты напрямую", node.DefaultDirectPath, "0644", func(raw []byte) error {
			_, err := splitdns.ParseDirectList(raw)
			return err
		}},
		{"учёт трафика", node.DefaultUsagePath, "0600", func(raw []byte) error {
			_, err := traffic.Parse(raw)
			return err
		}},
	}
}

// carry reads the files with read, which returns nothing for one that is not
// there. One that cannot be read or does not check out is left behind with a
// word about it: a bad file would keep the new server from starting.
func carry(read func(path string) (string, error), logf func(string, ...any)) []deploy.File {
	var out []deploy.File
	for _, f := range carriedFiles() {
		raw, err := read(f.path)
		if err == nil && raw == "" {
			continue
		}
		if err == nil {
			err = f.check([]byte(raw))
		}
		if err != nil {
			logf("  с прежнего сервера не перенесено: %s (%s)", f.what, firstLine(err))
			continue
		}
		out = append(out, deploy.File{What: f.what + " с прежнего сервера", Path: f.path, Mode: f.mode, Content: []byte(raw + "\n")})
	}
	return out
}

// carriedFrom fetches them from the server at ip. "up" is also what is run when
// that server is dead, so not reaching it is said and is not a failure.
func carriedFrom(ctx context.Context, ip string, signer ssh.Signer, hostKey string, logf func(string, ...any)) []deploy.File {
	dial, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cli, err := remote.Dial(dial, ip, "root", signer, hostKey)
	if err != nil {
		logf("  прежний сервер %s не отвечает (%s): устройства не перенести, они зарегистрируются заново,", ip, firstLine(err))
		logf("  а если включено одобрение, каждое снова попросит доступ в боте")
		return nil
	}
	defer cli.Close()
	return carry(func(path string) (string, error) {
		return cli.Run("test ! -f " + path + " || cat " + path)
	}, logf)
}
