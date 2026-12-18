package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jeremypoulter/google-sync/internal/config"
	"github.com/jeremypoulter/google-sync/internal/fakedrive"
	"github.com/jeremypoulter/google-sync/internal/fakegmail"
)

func TestHelpAndUsageErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), nil, &out, &errOut); code != 0 || !strings.Contains(out.String(), "signin") {
		t.Fatalf("help: code %d, out %q", code, out.String())
	}
	errOut.Reset()
	if code := run(context.Background(), []string{"bogus"}, &out, &errOut); code != 2 {
		t.Fatalf("unknown command: code %d", code)
	}
	for _, args := range [][]string{{"sync"}, {"sync", "photos"}} {
		if code := run(context.Background(), args, &out, &errOut); code != 2 {
			t.Fatalf("%v: code %d", args, code)
		}
	}
	if code := run(context.Background(), []string{"signin", "sideways", "--data-dir", t.TempDir()}, &out, &errOut); code != 2 {
		t.Fatalf("bad role: code %d, stderr %q", code, errOut.String())
	}
}

func TestStatusEmptyProfile(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"status", "--data-dir", t.TempDir(), "--profile", "kid1"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	s := out.String()
	if !strings.Contains(s, `Profile "kid1"`) || !strings.Contains(s, "0 of 5 checks passed") {
		t.Fatalf("unexpected status output:\n%s", s)
	}
}

func TestSignInWithoutClient(t *testing.T) {
	t.Setenv("GMIGRATE_CLIENT_ID", "")
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"signin", "old", "--data-dir", t.TempDir()}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "no OAuth client") {
		t.Fatalf("code %d, stderr %q", code, errOut.String())
	}
}

func TestSignedInAsChecksTheLiveMailbox(t *testing.T) {
	_, svc := fakegmail.New(t)
	ctx := context.Background()
	got, err := signedInAs(ctx, svc, config.RoleNew, "ME@example.com")
	if err != nil || got != "me@example.com" {
		t.Fatalf("matching sign-in: %q %v", got, err)
	}
	if _, err := signedInAs(ctx, svc, config.RoleNew, "someone@example.com"); err == nil || !strings.Contains(err.Error(), "gmigrate signin new") {
		t.Fatalf("mismatched sign-in: %v", err)
	}
}

func TestDriveSignedInAsChecksTheLiveAccount(t *testing.T) {
	_, svc := fakedrive.New(t, "me@example.com", "n")
	ctx := context.Background()
	got, err := driveSignedInAs(ctx, svc, config.RoleOld, "Me@Example.com")
	if err != nil || got != "me@example.com" {
		t.Fatalf("matching sign-in: %q %v", got, err)
	}
	if _, err := driveSignedInAs(ctx, svc, config.RoleOld, "other@example.com"); err == nil || !strings.Contains(err.Error(), "gmigrate signin old") {
		t.Fatalf("mismatched sign-in: %v", err)
	}
}
