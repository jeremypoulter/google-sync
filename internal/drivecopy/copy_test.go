package drivecopy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

func newService(t *testing.T, h http.Handler) *drive.Service {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	s, err := drive.NewService(context.Background(), option.WithHTTPClient(srv.Client()), option.WithEndpoint(srv.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type fakeSrc struct {
	shared, unshared bool
	shareEmail       string
	notify           string
	alreadyShared    bool // the new account already has access
	unshareFails     bool
	deletes          []string // every permission ID a delete was requested for
	listPages        bool     // serve the permission list in two pages
}

func (s *fakeSrc) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files/doc1", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "doc1", "name": "Plan", "mimeType": "application/vnd.google-apps.document", "modifiedTime": "2026-01-01T00:00:00Z"})
	})
	mux.HandleFunc("GET /files/doc1/permissions", func(w http.ResponseWriter, r *http.Request) {
		owner := map[string]string{"id": "owner", "type": "user", "emailAddress": "me@family.example"}
		shared := map[string]string{"id": "permX", "type": "user", "emailAddress": "Me@Gmail.com"}
		switch {
		case s.listPages && r.URL.Query().Get("pageToken") == "":
			// The destination's grant is only on the second page.
			writeJSON(w, map[string]any{"permissions": []any{owner}, "nextPageToken": "page2"})
		case s.listPages:
			writeJSON(w, map[string]any{"permissions": []any{shared}})
		case s.alreadyShared:
			writeJSON(w, map[string]any{"permissions": []any{owner, shared}})
		default:
			writeJSON(w, map[string]any{"permissions": []any{owner}})
		}
	})
	mux.HandleFunc("POST /files/doc1/permissions", func(w http.ResponseWriter, r *http.Request) {
		var p drive.Permission
		_ = json.NewDecoder(r.Body).Decode(&p)
		s.shared, s.shareEmail, s.notify = true, p.EmailAddress, r.URL.Query().Get("sendNotificationEmail")
		writeJSON(w, map[string]string{"id": "perm1"})
	})
	mux.HandleFunc("DELETE /files/doc1/permissions/{perm}", func(w http.ResponseWriter, r *http.Request) {
		s.deletes = append(s.deletes, r.PathValue("perm"))
		if s.unshareFails {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"backend error"}}`))
			return
		}
		s.unshared = true
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /files/doc1/revisions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"revisions": []any{map[string]string{"id": "r1", "modifiedTime": "2025-12-31T00:00:00Z"}}})
	})
	return mux
}

type fakeDst struct {
	existing    bool
	copyMeta    drive.File
	copyAttempt int
	notFoundFor int // return 404 for this many copy attempts
	// existingSrcMod / existingDstMod describe the existing copy: the source
	// modified time recorded on it and its own modified time.
	existingSrcMod, existingDstMod string
	trashed                        []string
	patches                        []drive.File
}

func (d *fakeDst) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /files", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("q"), "value='doc1'") {
			http.Error(w, "bad query "+r.URL.Query().Get("q"), 400)
			return
		}
		if d.existing {
			f := map[string]any{"id": "copy-old"}
			if d.existingSrcMod != "" {
				f["appProperties"] = map[string]string{PropSrcModified: d.existingSrcMod}
				f["modifiedTime"] = d.existingDstMod
			}
			writeJSON(w, map[string]any{"files": []any{f}})
			return
		}
		writeJSON(w, map[string]any{"files": []any{}})
	})
	mux.HandleFunc("POST /files/doc1/copy", func(w http.ResponseWriter, r *http.Request) {
		d.copyAttempt++
		if d.copyAttempt <= d.notFoundFor {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"File not found"}}`))
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&d.copyMeta)
		writeJSON(w, map[string]string{"id": "copy-new", "webViewLink": "https://docs.example/copy-new"})
	})
	mux.HandleFunc("PATCH /files/{id}", func(w http.ResponseWriter, r *http.Request) {
		var f drive.File
		_ = json.NewDecoder(r.Body).Decode(&f)
		d.patches = append(d.patches, f)
		if f.Trashed {
			d.trashed = append(d.trashed, r.PathValue("id"))
		}
		writeJSON(w, map[string]string{"id": r.PathValue("id")})
	})
	return mux
}

func TestCopySharesCopiesAndUnshares(t *testing.T) {
	src, dst := &fakeSrc{}, &fakeDst{notFoundFor: 2}
	c := &Copier{
		Src: newService(t, src.handler()), Dst: newService(t, dst.handler()),
		DstEmail: "me@gmail.com", DstFolder: "folderX", Sleep: func(time.Duration) {},
	}
	res, err := c.Copy(context.Background(), "doc1")
	if err != nil {
		t.Fatal(err)
	}
	if res.DestID != "copy-new" || res.Skipped {
		t.Fatalf("unexpected result %+v", res)
	}
	if !src.shared || src.shareEmail != "me@gmail.com" || src.notify != "false" {
		t.Errorf("share wrong: %+v", src)
	}
	if !src.unshared {
		t.Error("temporary share was not removed")
	}
	if dst.copyAttempt != 3 {
		t.Errorf("copy attempts = %d, want 3 (two 404 retries)", dst.copyAttempt)
	}
	if dst.copyMeta.AppProperties[PropSrcID] != "doc1" || len(dst.copyMeta.Parents) != 1 || dst.copyMeta.Parents[0] != "folderX" {
		t.Errorf("copy metadata = %+v", dst.copyMeta)
	}
}

func TestCopySkipsExisting(t *testing.T) {
	src, dst := &fakeSrc{}, &fakeDst{existing: true}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	res, err := c.Copy(context.Background(), "doc1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || res.DestID != "copy-old" {
		t.Fatalf("expected skip, got %+v", res)
	}
	if src.shared {
		t.Error("shared even though a copy exists")
	}
}

const srcMod = "2026-01-01T00:00:00Z"

func TestCopyEditedSourceReplacesUntouchedCopy(t *testing.T) {
	src, dst := &fakeSrc{}, &fakeDst{existing: true, existingSrcMod: "2025-06-01T00:00:00Z", existingDstMod: "2025-06-01T00:00:00Z"}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	res, err := c.Copy(context.Background(), "doc1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Replaced || res.Skipped || res.DestID != "copy-new" || res.Warning != "" {
		t.Fatalf("expected replace, got %+v", res)
	}
	if len(dst.trashed) != 1 || dst.trashed[0] != "copy-old" {
		t.Errorf("old copy not trashed: %v", dst.trashed)
	}
	if dst.copyMeta.AppProperties[PropSrcModified] != srcMod || dst.copyMeta.ModifiedTime != srcMod {
		t.Errorf("new copy should record the source modified time: %+v", dst.copyMeta)
	}
	if !src.unshared {
		t.Error("temporary share was not removed")
	}
	// After unsharing, the source's modified time is re-recorded on the copy.
	var rerecorded bool
	for _, p := range dst.patches {
		if p.AppProperties[PropSrcModified] == srcMod && p.ModifiedTime == srcMod {
			rerecorded = true
		}
	}
	if !rerecorded {
		t.Errorf("source modified time not re-recorded after unsharing: %+v", dst.patches)
	}
}

func TestCopyEditedSourceAndEditedCopyWarns(t *testing.T) {
	src, dst := &fakeSrc{}, &fakeDst{existing: true, existingSrcMod: "2025-06-01T00:00:00Z", existingDstMod: "2025-12-01T00:00:00Z"}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	res, err := c.Copy(context.Background(), "doc1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || res.Replaced || res.Warning == "" || res.DestID != "copy-old" {
		t.Fatalf("expected skip with warning, got %+v", res)
	}
	if src.shared || len(dst.trashed) != 0 || dst.copyAttempt != 0 {
		t.Errorf("nothing may be shared, copied or trashed: src=%+v dst=%+v", src, dst)
	}
}

func TestCopyUnchangedSourceSkipsEvenIfCopyEdited(t *testing.T) {
	src, dst := &fakeSrc{}, &fakeDst{existing: true, existingSrcMod: srcMod, existingDstMod: "2025-12-01T00:00:00Z"}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	res, err := c.Copy(context.Background(), "doc1")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped || res.Warning != "" || src.shared {
		t.Fatalf("expected quiet skip, got %+v", res)
	}
}

func TestCopyDefaultsToRootAndKeepsExistingShare(t *testing.T) {
	src, dst := &fakeSrc{alreadyShared: true}, &fakeDst{}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	if _, err := c.Copy(context.Background(), "doc1"); err != nil {
		t.Fatal(err)
	}
	if src.shared || src.unshared || len(src.deletes) != 0 {
		t.Errorf("existing share must be reused and kept: %+v", src)
	}
	if len(dst.copyMeta.Parents) != 1 || dst.copyMeta.Parents[0] != "root" {
		t.Errorf("parents = %v, want [root]", dst.copyMeta.Parents)
	}
}

func TestCopyFindsExistingShareOnLaterPage(t *testing.T) {
	src, dst := &fakeSrc{listPages: true}, &fakeDst{}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	if _, err := c.Copy(context.Background(), "doc1"); err != nil {
		t.Fatal(err)
	}
	if src.shared || len(src.deletes) != 0 {
		t.Errorf("grant on page 2 must be found and left alone: %+v", src)
	}
}

func TestUnshare404NeedsVisibleFile(t *testing.T) {
	// Permission delete returns 404 for perm "gone"; the file is visible
	// (doc1) so that counts as removed. For an unknown file, the 404 must
	// not be taken as success.
	mux := http.NewServeMux()
	notFound := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
	}
	mux.HandleFunc("DELETE /files/doc1/permissions/gone", notFound)
	mux.HandleFunc("DELETE /files/other/permissions/gone", notFound)
	mux.HandleFunc("GET /files/doc1", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, map[string]string{"id": "doc1"}) })
	mux.HandleFunc("GET /files/other", notFound)
	c := &Copier{Src: newService(t, mux)}
	if err := c.Unshare(context.Background(), "doc1", "gone"); err != nil {
		t.Errorf("visible file, gone permission: %v", err)
	}
	if err := c.Unshare(context.Background(), "other", "gone"); err == nil {
		t.Error("404 for a file this account cannot see was accepted as removed")
	}
}

func TestCopyReportsFailedCleanup(t *testing.T) {
	src, dst := &fakeSrc{unshareFails: true}, &fakeDst{}
	c := &Copier{Src: newService(t, src.handler()), Dst: newService(t, dst.handler()), DstEmail: "me@gmail.com"}
	res, err := c.Copy(context.Background(), "doc1")
	var ce *CleanupError
	if !errors.As(err, &ce) || ce.FileID != "doc1" || ce.PermID != "perm1" {
		t.Fatalf("err = %v, want CleanupError for doc1/perm1", err)
	}
	if res == nil || res.DestID != "copy-new" {
		t.Fatalf("result should still report the copy: %+v", res)
	}
	src.unshareFails = false
	if err := c.Unshare(context.Background(), ce.FileID, ce.PermID); err != nil || !src.unshared {
		t.Fatalf("retrying cleanup: err=%v unshared=%v", err, src.unshared)
	}
}

func TestEscapeQuery(t *testing.T) {
	if got := escapeQuery(`a'b\c`); got != `a\'b\\c` {
		t.Fatalf("got %s", got)
	}
}
