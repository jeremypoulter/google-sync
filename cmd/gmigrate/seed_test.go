package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/profile"
	"github.com/jeremypoulter/google-sync/internal/tokenstore"
)

func TestSeedTestRefusesTheWrongAccount(t *testing.T) {
	t.Setenv("GMIGRATE_CLIENT_ID", "id")
	dir := t.TempDir()
	seedTest := func(args ...string) (int, string) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), append([]string{"seed-test", "--data-dir", dir}, args...), &out, &errOut)
		return code, errOut.String()
	}
	if code, msg := seedTest("--account", "test@family.example"); code != 1 || !strings.Contains(msg, "signin old") {
		t.Errorf("not signed in: %d %q", code, msg)
	}

	p, err := profile.Open(dir, "default")
	if err != nil {
		t.Fatal(err)
	}
	tok := &oauth2.Token{AccessToken: "x", RefreshToken: "y", Expiry: time.Now().Add(time.Hour)}
	if err := p.SaveToken(config.RoleOld, &tokenstore.Record{Token: tok, ObtainedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p.Accounts[config.RoleOld] = &profile.Account{Email: "real.person@family.example"}
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 2, "name the test account"},
		{[]string{"--account", "test@family.example"}, 1, "nothing was added"},
		{[]string{"--account", "real.person@family.example"}, 1, "signin new"},
		{[]string{"--account", "real.person@family.example", "--only", "photos"}, 2, "--only gmail"},
		{[]string{"test@family.example"}, 2, "only flags"},
	} {
		if code, msg := seedTest(tc.args...); code != tc.code || !strings.Contains(msg, tc.want) {
			t.Errorf("%v: got %d %q, want %d %q", tc.args, code, msg, tc.code, tc.want)
		}
	}
}

func TestSeedReachesChecksTheLiveAccount(t *testing.T) {
	_, svc := fakedrive.New(t, "new@gmail.example", "d")
	ctx := context.Background()
	if err := seedReaches(ctx, svc, config.RoleNew, "New@gmail.example"); err != nil {
		t.Error(err)
	}
	if err := seedReaches(ctx, svc, config.RoleNew, "earlier@gmail.example"); err == nil || !strings.Contains(err.Error(), "signin new") {
		t.Errorf("wrong account: %v", err)
	}
}
