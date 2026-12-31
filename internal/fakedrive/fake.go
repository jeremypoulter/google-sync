// Package fakedrive is an in-memory Drive API server for tests. Two servers
// can be linked so the destination's files.copy reads from the source, as
// the real copy does when a file is shared across accounts. It mimics the
// behaviours the sync relies on, including sharing moving a file's
// modifiedTime, and keeps a change log for changes.list.
package fakedrive

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

// FolderMime is Drive's folder MIME type.
const FolderMime = "application/vnd.google-apps.folder"

// File is one stored file.
type File struct {
	ID           string
	Name         string
	MimeType     string
	Parents      []string
	Modified     time.Time
	MD5          string
	Size         int64
	Trashed      bool
	NotOwned     bool // shared with this account, owned by someone else
	AppProps     map[string]string
	Perms        []*drive.Permission
	Content      string
	CopyDisabled bool
	Revisions    int       // content revisions; Edit adds one
	RevTime      time.Time // newest revision's time; Edit moves it
	Version      int64     // goes up with every change, as in Drive
}

// Server is a fake Drive for one account.
type Server struct {
	mu      sync.Mutex
	quota   Quota
	prefix  string
	Email   string
	files   map[string]*File
	order   []string
	nextID  int
	clock   time.Time
	changes []string // file IDs, one per change; index+1 is the change number
	fault   func(r *http.Request) (int, string)
	// Source is the linked source server, for files.copy.
	Source *Server
	// PageSize caps list pages.
	PageSize int
	// Copies counts successful files.copy calls.
	Copies int

	client *http.Client
	conns  atomic.Int64 // open server-side connections
}

// Quota is what about.get reports as storageQuota. Limit 0 means unlimited.
type Quota struct {
	Limit, Usage, UsageInDrive, UsageInDriveTrash int64
}

// SetQuota sets what about.get reports.
func (s *Server) SetQuota(q Quota) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quota = q
}

// New starts a fake server for an account and returns it with a service.
func New(t testing.TB, email, idPrefix string) (*Server, *drive.Service) {
	t.Helper()
	s := &Server{
		Email: email,
		files: map[string]*File{},
		clock: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	s.prefix = idPrefix
	root := &File{ID: idPrefix + "root", Name: "My Drive", MimeType: FolderMime}
	s.files["root"] = root
	s.files[root.ID] = root
	srv := httptest.NewUnstartedServer(s)
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			s.conns.Add(1)
		case http.StateClosed, http.StateHijacked:
			s.conns.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	s.client = srv.Client()
	svc, err := drive.NewService(context.Background(), option.WithHTTPClient(srv.Client()), option.WithEndpoint(srv.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	return s, svc
}

// Settle waits until every request a client has sent, including ones it
// gave up on, has been handled or dropped. A cancelled run can leave a
// request still on its way to the server; without this it could land after
// the next run has already looked for it.
func (s *Server) Settle(t testing.TB) {
	t.Helper()
	s.client.CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for s.conns.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("fake Drive still has %d open connections", s.conns.Load())
		}
		time.Sleep(time.Millisecond)
		s.client.CloseIdleConnections()
	}
}

// prefix is put in front of every ID so source and destination IDs differ.
func (s *Server) id() string {
	s.nextID++
	return fmt.Sprintf("%s%04d", s.prefix, s.nextID)
}

func (s *Server) tick() time.Time {
	s.clock = s.clock.Add(time.Minute)
	return s.clock
}

func (s *Server) changed(id string) {
	s.changes = append(s.changes, id)
	if f, ok := s.files[id]; ok {
		f.Version++
	}
}

// SetFault installs a function asked before each request (with the server
// locked); a non-zero status makes it answer with that status and reason.
func (s *Server) SetFault(f func(r *http.Request) (int, string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fault = f
}

// RootID is the ID of My Drive.
func (s *Server) RootID() string { return s.files["root"].ID }

// AddFolder creates a folder; parent "" means My Drive.
func (s *Server) AddFolder(name, parent string) string {
	return s.AddFile(&File{Name: name, MimeType: FolderMime, Parents: []string{parent}})
}

// AddFile stores a file (its ID, times and checksum are filled in) and
// returns its ID. A parent of "" means My Drive.
func (s *Server) AddFile(f *File) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(f)
}

func (s *Server) add(f *File) string {
	cp := *f
	cp.ID = s.id()
	if len(cp.Parents) == 0 || cp.Parents[0] == "" {
		cp.Parents = []string{s.RootID()}
	}
	if cp.Modified.IsZero() {
		cp.Modified = s.tick()
	}
	if cp.MimeType == "" {
		cp.MimeType = "text/plain"
	}
	if cp.MimeType != FolderMime && !strings.HasPrefix(cp.MimeType, "application/vnd.google-apps.") && cp.MD5 == "" {
		cp.MD5 = fmt.Sprintf("md5-%s", cp.Content)
		cp.Size = int64(len(cp.Content))
	}
	cp.AppProps = clone(cp.AppProps)
	s.files[cp.ID] = &cp
	s.order = append(s.order, cp.ID)
	s.changed(cp.ID)
	return cp.ID
}

// Edit changes a file's content, moving its modifiedTime.
func (s *Server) Edit(id, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.EditLocked(id, content)
}

// EditLocked is Edit for use inside a fault hook, which runs with the
// server already locked.
func (s *Server) EditLocked(id, content string) {
	f := s.files[id]
	f.Content, f.Modified = content, s.tick()
	f.Revisions++
	f.RevTime = f.Modified
	if f.MD5 != "" {
		f.MD5, f.Size = "md5-"+content, int64(len(content))
	}
	s.changed(id)
}

// Rename renames a file.
func (s *Server) Rename(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[id].Name = name
	s.files[id].Modified = s.tick()
	s.changed(id)
}

// Move moves a file to another folder ("" for My Drive).
func (s *Server) Move(id, parent string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if parent == "" {
		parent = s.RootID()
	}
	s.files[id].Parents = []string{parent}
	s.changed(id)
}

// Trash moves a file to the trash.
func (s *Server) Trash(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TrashLocked(id)
}

// TrashLocked is Trash for use inside a fault hook.
func (s *Server) TrashLocked(id string) {
	s.files[id].Trashed = true
	s.changed(id)
}

// Get returns a copy of a file, or nil.
func (s *Server) Get(id string) *File {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[id]
	if !ok {
		return nil
	}
	cp := *f
	cp.AppProps = clone(f.AppProps)
	cp.Perms = slices.Clone(f.Perms)
	return &cp
}

// Files returns copies of every file except My Drive itself, in creation
// order; trashed ones are left out unless withTrashed.
func (s *Server) Files(withTrashed bool) []File {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []File
	for _, id := range s.order {
		f := s.files[id]
		if f.Trashed && !withTrashed {
			continue
		}
		cp := *f
		cp.AppProps = clone(f.AppProps)
		out = append(out, cp)
	}
	return out
}

// Path returns a file's folder path, e.g. "A/B/name".
func (s *Server) Path(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var parts []string
	for f := s.files[id]; f != nil && f.ID != s.RootID(); {
		parts = append([]string{f.Name}, parts...)
		if len(f.Parents) == 0 {
			break
		}
		f = s.files[f.Parents[0]]
	}
	return strings.Join(parts, "/")
}

func clone(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, code int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": code, "message": reason, "errors": []map[string]string{{"reason": reason}},
	}})
}

func (s *Server) wire(f *File) *drive.File {
	owner := s.Email
	if f.NotOwned {
		owner = "someone@else.example"
	}
	return &drive.File{
		Id: f.ID, Name: f.Name, MimeType: f.MimeType, Parents: f.Parents,
		ModifiedTime: f.Modified.Format(time.RFC3339Nano), Md5Checksum: f.MD5, Size: f.Size, Version: f.Version,
		Trashed: f.Trashed, AppProperties: f.AppProps, OwnedByMe: !f.NotOwned,
		Owners:       []*drive.User{{EmailAddress: owner, Me: !f.NotOwned}},
		WebViewLink:  "https://drive.example/" + f.ID,
		Capabilities: &drive.FileCapabilities{CanCopy: !f.CopyDisabled, CanShare: true, CanDownload: true},
	}
}

var appPropRE = regexp.MustCompile(`appProperties has \{ key='([^']*)' and value='((?:[^'\\]|\\.)*)' \}`)

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		code, reason := s.fault(r)
		if code != 0 && reason == ApplyThenFail {
			// Apply the request, then answer as if the answer was lost.
			s.serve(httptest.NewRecorder(), r)
			apiError(w, code, "backendError")
			return
		}
		if code != 0 {
			apiError(w, code, reason)
			return
		}
	}
	s.serve(w, r)
}

// ApplyThenFail as a fault's reason applies the request and then answers
// with the fault's status, like an update whose answer was lost.
const ApplyThenFail = "applyThenFail"

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/files":
		s.list(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/files":
		var in drive.File
		_ = json.NewDecoder(r.Body).Decode(&in)
		id := s.add(&File{Name: in.Name, MimeType: in.MimeType, Parents: s.resolveParents(in.Parents), AppProps: in.AppProperties})
		writeJSON(w, s.wire(s.files[id]))
	case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
		s.upload(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/about":
		q := map[string]string{
			"usage":             strconv.FormatInt(s.quota.Usage, 10),
			"usageInDrive":      strconv.FormatInt(s.quota.UsageInDrive, 10),
			"usageInDriveTrash": strconv.FormatInt(s.quota.UsageInDriveTrash, 10),
		}
		if s.quota.Limit > 0 {
			q["limit"] = strconv.FormatInt(s.quota.Limit, 10)
		}
		writeJSON(w, map[string]any{"storageQuota": q, "user": map[string]string{"emailAddress": s.Email}})
	case r.Method == http.MethodGet && r.URL.Path == "/changes/startPageToken":
		writeJSON(w, map[string]any{"startPageToken": strconv.Itoa(len(s.changes) + 1)})
	case r.Method == http.MethodGet && r.URL.Path == "/changes":
		s.changesList(w, r)
	case len(parts) == 3 && parts[0] == "files" && parts[2] == "copy" && r.Method == http.MethodPost:
		s.copyFrom(w, r, parts[1])
	case len(parts) >= 2 && parts[0] == "files":
		f, ok := s.files[parts[1]]
		if !ok {
			apiError(w, http.StatusNotFound, "notFound")
			return
		}
		switch {
		case len(parts) == 2 && r.Method == http.MethodGet:
			writeJSON(w, s.wire(f))
		case len(parts) == 2 && r.Method == http.MethodPatch:
			s.update(w, r, f)
		case len(parts) == 3 && parts[2] == "revisions" && r.Method == http.MethodGet:
			revs := []map[string]string{}
			for i := 0; i <= f.Revisions; i++ {
				revs = append(revs, map[string]string{"id": strconv.Itoa(i + 1), "modifiedTime": f.RevTime.Format(time.RFC3339Nano)})
			}
			writeJSON(w, map[string]any{"revisions": revs})
		case len(parts) >= 3 && parts[2] == "permissions":
			s.permissions(w, r, f, parts[3:])
		default:
			apiError(w, http.StatusNotFound, "no fake for "+r.Method+" "+r.URL.Path)
		}
	default:
		apiError(w, http.StatusNotFound, "no fake for "+r.Method+" "+r.URL.Path)
	}
}

// upload handles files.create with content sent in one multipart request.
// Asking for a Google type converts the content, as Drive does, so the file
// then has no checksum.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		apiError(w, http.StatusBadRequest, "badContentType")
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	var in drive.File
	var content []byte
	meta, err := mr.NextPart()
	if err == nil {
		err = json.NewDecoder(meta).Decode(&in)
	}
	var body *multipart.Part
	if err == nil {
		body, err = mr.NextPart()
	}
	if err == nil {
		content, err = io.ReadAll(body)
	}
	if err != nil {
		apiError(w, http.StatusBadRequest, "badUpload")
		return
	}
	f := &File{Name: in.Name, MimeType: in.MimeType, Parents: s.resolveParents(in.Parents), AppProps: in.AppProperties, Content: string(content)}
	if f.MimeType == "" {
		f.MimeType = body.Header.Get("Content-Type")
	}
	if !strings.HasPrefix(f.MimeType, "application/vnd.google-apps.") {
		f.MD5 = fmt.Sprintf("%x", md5.Sum(content))
		f.Size = int64(len(content))
	}
	writeJSON(w, s.wire(s.files[s.add(f)]))
}

func (s *Server) resolveParents(p []string) []string {
	if len(p) == 0 || p[0] == "root" {
		return []string{s.RootID()}
	}
	return p
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	var match []*File
	m := appPropRE.FindStringSubmatch(q)
	for _, id := range s.order {
		f := s.files[id]
		if strings.Contains(q, "trashed = false") && f.Trashed {
			continue
		}
		if strings.Contains(q, "'me' in owners") && f.NotOwned {
			continue
		}
		if m != nil && f.AppProps[m[1]] != strings.ReplaceAll(m[2], `\'`, `'`) {
			continue
		}
		if strings.Contains(q, "mimeType = '"+FolderMime+"'") && f.MimeType != FolderMime {
			continue
		}
		match = append(match, f)
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if size <= 0 {
		size = 100
	}
	if s.PageSize > 0 && s.PageSize < size {
		size = s.PageSize
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	end := min(start+size, len(match))
	out := map[string]any{}
	files := []*drive.File{}
	for _, f := range match[start:end] {
		files = append(files, s.wire(f))
	}
	out["files"] = files
	if end < len(match) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, out)
}

func (s *Server) update(w http.ResponseWriter, r *http.Request, f *File) {
	var in map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&in)
	if v, ok := in["name"]; ok {
		_ = json.Unmarshal(v, &f.Name)
	}
	if v, ok := in["trashed"]; ok {
		_ = json.Unmarshal(v, &f.Trashed)
	}
	if v, ok := in["appProperties"]; ok {
		var props map[string]string
		_ = json.Unmarshal(v, &props)
		if f.AppProps == nil {
			f.AppProps = map[string]string{}
		}
		for k, val := range props {
			f.AppProps[k] = val
		}
	}
	touched := false
	if v, ok := in["modifiedTime"]; ok {
		var t string
		_ = json.Unmarshal(v, &t)
		if tm, err := time.Parse(time.RFC3339Nano, t); err == nil {
			f.Modified = tm
			touched = true
		}
	}
	if add := r.URL.Query().Get("addParents"); add != "" {
		rem := strings.Split(r.URL.Query().Get("removeParents"), ",")
		f.Parents = slices.DeleteFunc(f.Parents, func(p string) bool { return slices.Contains(rem, p) })
		f.Parents = append(f.Parents, s.resolveParents([]string{add})...)
	}
	if _, ok := in["name"]; ok && !touched {
		f.Modified = s.tick()
	}
	s.changed(f.ID)
	writeJSON(w, s.wire(f))
}

func (s *Server) permissions(w http.ResponseWriter, r *http.Request, f *File, rest []string) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		perms := append([]*drive.Permission{{Id: "owner", Type: "user", Role: "owner", EmailAddress: s.Email}}, f.Perms...)
		writeJSON(w, map[string]any{"permissions": perms})
	case len(rest) == 0 && r.Method == http.MethodPost:
		var p drive.Permission
		_ = json.NewDecoder(r.Body).Decode(&p)
		p.Id = fmt.Sprintf("perm-%s-%d", f.ID, len(f.Perms)+1)
		f.Perms = append(f.Perms, &p)
		// Real Drive moves modifiedTime when sharing changes.
		f.Modified = s.tick()
		s.changed(f.ID)
		writeJSON(w, map[string]string{"id": p.Id})
	case len(rest) == 1 && r.Method == http.MethodDelete:
		i := slices.IndexFunc(f.Perms, func(p *drive.Permission) bool { return p.Id == rest[0] })
		if i < 0 {
			apiError(w, http.StatusNotFound, "notFound")
			return
		}
		f.Perms = slices.Delete(f.Perms, i, i+1)
		f.Modified = s.tick()
		s.changed(f.ID)
		w.WriteHeader(http.StatusNoContent)
	default:
		apiError(w, http.StatusNotFound, "no fake for permissions "+r.Method)
	}
}

// copyFrom handles files.copy on the destination: the file must be in the
// linked source and shared with this account.
func (s *Server) copyFrom(w http.ResponseWriter, r *http.Request, srcID string) {
	if s.Source == nil {
		apiError(w, http.StatusNotFound, "notFound")
		return
	}
	s.Source.mu.Lock()
	src, ok := s.Source.files[srcID]
	var sf File
	if ok {
		sf = *src
	}
	shared := ok && slices.ContainsFunc(src.Perms, func(p *drive.Permission) bool {
		return strings.EqualFold(p.EmailAddress, s.Email)
	})
	s.Source.mu.Unlock()
	if !shared {
		apiError(w, http.StatusNotFound, "notFound")
		return
	}
	if sf.CopyDisabled {
		apiError(w, http.StatusForbidden, "cannotCopyFile")
		return
	}
	var in drive.File
	_ = json.NewDecoder(r.Body).Decode(&in)
	nf := &File{
		Name: sf.Name, MimeType: sf.MimeType, MD5: sf.MD5, Size: sf.Size, Content: sf.Content,
		Parents: s.resolveParents(in.Parents), AppProps: in.AppProperties,
	}
	if in.Name != "" {
		nf.Name = in.Name
	}
	if t, err := time.Parse(time.RFC3339Nano, in.ModifiedTime); err == nil {
		nf.Modified = t
	}
	id := s.add(nf)
	s.Copies++
	writeJSON(w, s.wire(s.files[id]))
}

func (s *Server) changesList(w http.ResponseWriter, r *http.Request) {
	start, err := strconv.Atoi(r.URL.Query().Get("pageToken"))
	if err != nil || start < 1 {
		apiError(w, http.StatusBadRequest, "invalidPageToken")
		return
	}
	size := 100
	if s.PageSize > 0 {
		size = s.PageSize
	}
	end := min(start-1+size, len(s.changes))
	var out []*drive.Change
	seen := map[string]bool{}
	for _, id := range s.changes[start-1 : end] {
		if seen[id] {
			continue
		}
		seen[id] = true
		f := s.files[id]
		c := &drive.Change{FileId: id, ChangeType: "file"}
		if f == nil {
			c.Removed = true
		} else {
			c.File = s.wire(f)
		}
		out = append(out, c)
	}
	resp := map[string]any{"changes": out}
	if end < len(s.changes) {
		resp["nextPageToken"] = strconv.Itoa(end + 1)
	} else {
		resp["newStartPageToken"] = strconv.Itoa(len(s.changes) + 1)
	}
	writeJSON(w, resp)
}
