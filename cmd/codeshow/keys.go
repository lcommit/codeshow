package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/store"
)

func cmdKeys(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: codeshow keys new|list|revoke")
	}
	sub, args := args[0], args[1:]
	fset := flag.NewFlagSet("keys "+sub, flag.ExitOnError)
	load := commonFlags(fset)
	name := fset.String("name", "key", "name for the new key")
	expires := fset.Duration("expires", 0, "expire the new key after this long (e.g. 720h); 0 = never")
	scopes := fset.String("scopes", store.ScopePushLive, "comma-separated scopes for the new key: push-live, read-private")
	pos := parseArgs(fset, args)
	c, err := load()
	if err != nil {
		return err
	}
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.EnsureAdmin(ctx); err != nil {
		return err
	}
	switch sub {
	case "new", "create":
		var exp *time.Time
		if *expires > 0 {
			t := time.Now().Add(*expires)
			exp = &t
		}
		token, k, err := st.CreateKey(ctx, 1, *name, strings.Split(*scopes, ","), exp)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "new key %q (id %d), shown once:\n", k.Name, k.ID)
		fmt.Println(token)
		return nil
	case "list", "ls":
		keys, err := st.ListKeys(ctx, 0)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tPREFIX\tNAME\tCREATED\tLAST USED\tEXPIRES\tSTATUS")
		for _, k := range keys {
			status := "active"
			if k.Revoked != nil {
				status = "revoked"
			} else if k.Expires != nil && time.Now().After(*k.Expires) {
				status = "expired"
			}
			fmt.Fprintf(tw, "%d\t%s…\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Prefix, k.Name, k.Created.Format("2006-01-02 15:04"), fmtTime(k.LastUsed), fmtTime(k.Expires), status)
		}
		return tw.Flush()
	case "revoke":
		if len(pos) != 1 {
			return errors.New("usage: codeshow keys revoke <id|prefix>")
		}
		if err := st.RevokeKey(ctx, 0, strings.TrimSuffix(pos[0], "…")); err != nil {
			return fmt.Errorf("revoke %s: %w", pos[0], err)
		}
		fmt.Println("revoked")
		return nil
	}
	return fmt.Errorf("unknown keys command %q", sub)
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func cmdSessions(args []string) error {
	fset := flag.NewFlagSet("sessions", flag.ExitOnError)
	load := commonFlags(fset)
	if pos := parseArgs(fset, args); len(pos) > 0 {
		return fmt.Errorf("sessions: unexpected argument %q", pos[0])
	}
	c, err := load()
	if err != nil {
		return err
	}
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	list, err := st.ListSessions(context.Background(), 0)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tTITLE\tSTARTED\tSTATE\tSNAPSHOT")
	for _, ss := range list {
		state, snap := "live", ss.Manifest
		if ss.Ended != nil {
			state, snap = "ended", ss.Final
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", ss.ID, ss.Title, ss.Started.Local().Format("2006-01-02 15:04"), state, snap)
	}
	return tw.Flush()
}

// clientKey finds the API key the way the Neovim plugin does: $CODESHOW_KEY, then
// ~/.config/codeshow/key.
func clientKey() (string, error) {
	if k := strings.TrimSpace(os.Getenv("CODESHOW_KEY")); k != "" {
		return k, nil
	}
	b, err := os.ReadFile(filepath.Join(config.ConfigDir(), "key"))
	if err != nil {
		return "", errors.New("no key: set CODESHOW_KEY or write it to ~/.config/codeshow/key")
	}
	return strings.TrimSpace(string(b)), nil
}

func apiCall(method, url, key string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	cl := &http.Client{Timeout: 20 * time.Second}
	res, err := cl.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("%s %s: HTTP %d %s", method, req.URL.Path, res.StatusCode, e.Error)
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// cmdEnd freezes sessions through the running server, so open viewers switch to the frozen link.
func cmdEnd(args []string) error {
	fset := flag.NewFlagSet("end", flag.ExitOnError)
	load := commonFlags(fset)
	srv := fset.String("server", "", "server URL (default $CODESHOW_SERVER or http://<listen>)")
	ids := parseArgs(fset, args)
	c, err := load()
	if err != nil {
		return err
	}
	base := *srv
	if base == "" {
		base = os.Getenv("CODESHOW_SERVER")
	}
	if base == "" {
		base = "http://" + c.Listen
	}
	base = strings.TrimSuffix(base, "/")
	key, err := clientKey()
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		var list struct {
			Sessions []struct {
				ID    string `json:"id"`
				Ended bool   `json:"ended"`
			} `json:"sessions"`
		}
		if err := apiCall("GET", base+"/api/v1/sessions", key, nil, &list); err != nil {
			return err
		}
		for _, s := range list.Sessions {
			if !s.Ended {
				ids = append(ids, s.ID)
			}
		}
		if len(ids) == 0 {
			fmt.Println("no live sessions")
			return nil
		}
	}
	for _, id := range ids {
		var res struct{ Final, Link string }
		if err := apiCall("POST", base+"/api/v1/sessions/"+id+"/end", key, map[string]any{}, &res); err != nil {
			return err
		}
		fmt.Printf("%s ended → %s\n", id, res.Link)
	}
	return nil
}
