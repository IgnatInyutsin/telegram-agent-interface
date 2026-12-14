package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/ignat/telegram-agent-interface/internal/app"
	"github.com/ignat/telegram-agent-interface/internal/config"
	"github.com/ignat/telegram-agent-interface/internal/store"
)

func usage() {
	fmt.Fprintf(os.Stderr, `telegram-agent-interface — MCP gateway for sending Telegram messages

Usage:
  telegram-agent-interface [run]                  start MCP server (default)
  telegram-agent-interface key create [--label L] [--session SES]
  telegram-agent-interface key list
  telegram-agent-interface key revoke (--session SES | --id N)

Environment for run: TELEGRAM_BOT_TOKEN, TELEGRAM_CHAT_ID, TOKEN_ENC_KEY (64 hex chars),
optional DB_PATH, LISTEN_ADDR, RATE_LIMIT_PER_MINUTE.
`)
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] != "run" {
		switch args[0] {
		case "key":
			if err := runKeyCommand(args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			return
		case "help", "-h", "--help":
			usage()
			return
		default:
			usage()
			os.Exit(2)
		}
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("configuration error", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.Run(ctx, cfg, logger); err != nil {
		logger.Error("service exited with error", "error", err)
		os.Exit(1)
	}
	logger.Info("telegram-agent-interface service stopped")
}

func keyDBPath() string {
	if p := strings.TrimSpace(os.Getenv("DB_PATH")); p != "" {
		return p
	}
	return config.DefaultDBPath()
}

func runKeyCommand(args []string) error {
	if len(args) == 0 {
		usage()
		return errors.New("missing key subcommand (create, list, revoke)")
	}
	st, err := store.Open(keyDBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()

	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("key create", flag.ContinueOnError)
		label := fs.String("label", "", "human-readable key label")
		session := fs.String("session", "", "bind the key to this OpenCode session id immediately")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		var bound *string
		if strings.TrimSpace(*session) != "" {
			s := strings.TrimSpace(*session)
			bound = &s
		}
		token, _, err := st.CreateAPIKey(*label, bound, now)
		if err != nil {
			return err
		}
		// The token is printed exactly once to stdout and never stored in plaintext.
		fmt.Println(token)
		return nil

	case "list":
		keys, err := st.ListAPIKeys()
		if err != nil {
			return err
		}
		fmt.Println("ID\tLABEL\tBOUND_SESSION\tCREATED\tLAST_USED\tREVOKED")
		for _, k := range keys {
			bound := "-"
			if k.BoundSessionID != nil {
				bound = *k.BoundSessionID
			}
			lastUsed := "-"
			if k.LastUsedAt != nil {
				lastUsed = k.LastUsedAt.Format(time.RFC3339)
			}
			revoked := "-"
			if k.RevokedAt != nil {
				revoked = k.RevokedAt.Format(time.RFC3339)
			}
			fmt.Printf("%d\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Label, bound, k.CreatedAt.Format(time.RFC3339), lastUsed, revoked)
		}
		return nil

	case "revoke":
		fs := flag.NewFlagSet("key revoke", flag.ContinueOnError)
		session := fs.String("session", "", "revoke active keys bound to this session")
		id := fs.Int64("id", 0, "revoke key by id")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		sess := strings.TrimSpace(*session)
		switch {
		case sess != "" && *id != 0:
			return errors.New("pass either --session or --id, not both")
		case sess != "":
			n, err := st.RevokeAPIKeysBySession(sess, now)
			if err != nil {
				return err
			}
			fmt.Printf("revoked %d key(s)\n", n)
			return nil
		case *id != 0:
			if err := st.RevokeAPIKeyByID(*id, now); err != nil {
				return err
			}
			fmt.Println("revoked 1 key")
			return nil
		default:
			return errors.New("pass --session or --id")
		}
	default:
		usage()
		return fmt.Errorf("unknown key subcommand %q", args[0])
	}
}
