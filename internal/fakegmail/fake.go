// Package fakegmail is an in-memory Gmail API server for tests: enough of
// messages, labels, import, profile and history for the sync engine, with
// hooks to inject errors. It is stateful, so a test can run a sync, change
// the mailbox and run again.
package fakegmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/api/gmail/v1"
	"google.golang.org/api/option"
)

// Message is one stored message.
type Message struct {
	ID     string
	Thread string // the first message's ID, unless inserted into a thread
	Raw    []byte
	Labels []string
}

// Server is a fake mailbox.
type Server struct {
	mu      sync.Mutex
	msgs    map[string]*Message
	order   []string // insertion order; listed newest first
	labels  map[string]*gmail.Label
	nextID  int
	history uint64
	records []*gmail.History
	// oldestHistory is the first history ID still kept; asking for history
	// from before it gets a 404, as Gmail does after about a week.
	oldestHistory uint64
	Imported      []string // IDs created by messages.import, in order
	Modified      int      // messages.modify calls

	fault func(r *http.Request) (status int, reason string)
	// PageSize caps list pages (default: maxResults from the request).
	PageSize int
	// SparseHistory leaves labels out of messageAdded history records, as
	// Gmail may.
	SparseHistory bool
	labelSeq      int

	client *http.Client
	conns  atomic.Int64 // open server-side connections
}

// Settle waits until every request a client has sent, including ones it
// gave up on, has been handled or dropped. A cancelled run can leave a
// request still on its way to the server; without this it could land after
// the next run has already looked for it, which a real server would only do
// within a far smaller window.
func (s *Server) Settle(t testing.TB) {
	t.Helper()
	s.client.CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for s.conns.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("fake Gmail still has %d open connections", s.conns.Load())
		}
		time.Sleep(time.Millisecond)
		s.client.CloseIdleConnections()
	}
}

// New starts a fake server and returns it with a client service for it.
func New(t testing.TB) (*Server, *gmail.Service) {
	t.Helper()
	s := &Server{
		msgs:    map[string]*Message{},
		labels:  map[string]*gmail.Label{},
		history: 1000,
	}
	for _, id := range []string{"INBOX", "SENT", "STARRED", "IMPORTANT", "UNREAD", "TRASH", "SPAM", "DRAFT", "CHAT",
		"CATEGORY_SOCIAL", "CATEGORY_PROMOTIONS", "CATEGORY_UPDATES", "CATEGORY_FORUMS"} {
		s.labels[id] = &gmail.Label{Id: id, Name: id, Type: "system"}
	}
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
	svc, err := gmail.NewService(context.Background(), option.WithHTTPClient(srv.Client()), option.WithEndpoint(srv.URL+"/"))
	if err != nil {
		t.Fatal(err)
	}
	return s, svc
}

// Raw builds a minimal RFC 822 message. An empty messageID leaves the
// header out.
func Raw(messageID, subject string) []byte {
	var b strings.Builder
	if messageID != "" {
		fmt.Fprintf(&b, "Message-ID: <%s>\r\n", messageID)
	}
	fmt.Fprintf(&b, "From: a@family.example\r\nTo: b@example.com\r\nSubject: %s\r\nDate: Mon, 2 Jan 2023 10:00:00 +0000\r\n\r\nbody of %s\r\n", subject, subject)
	return []byte(b.String())
}

// SetFault installs a function asked before each request; a non-zero status
// makes the server answer with that status and reason instead. nil removes
// it. The function runs with the server locked.
func (s *Server) SetFault(f func(r *http.Request) (status int, reason string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fault = f
}

// Add stores a message and returns its ID.
func (s *Server) Add(raw []byte, labels ...string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.add(raw, labels)
}

func (s *Server) add(raw []byte, labels []string) string {
	s.nextID++
	id := fmt.Sprintf("m%04d", s.nextID)
	s.msgs[id] = &Message{ID: id, Thread: id, Raw: raw, Labels: slices.Clone(labels)}
	s.order = append(s.order, id)
	ref := &gmail.Message{Id: id, LabelIds: slices.Clone(labels)}
	if s.SparseHistory {
		ref.LabelIds = nil
	}
	s.record(&gmail.History{MessagesAdded: []*gmail.HistoryMessageAdded{{Message: ref}}})
	return id
}

func (s *Server) record(h *gmail.History) {
	s.history++
	h.Id = s.history
	s.records = append(s.records, h)
}

// SetLabels adds and removes labels on a message, recording history.
func (s *Server) SetLabels(id string, add, remove []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modify(id, add, remove)
}

func (s *Server) modify(id string, add, remove []string) bool {
	m, ok := s.msgs[id]
	if !ok {
		return false
	}
	ref := &gmail.Message{Id: id}
	var added, removed []string
	for _, l := range add {
		if !slices.Contains(m.Labels, l) {
			m.Labels = append(m.Labels, l)
			added = append(added, l)
		}
	}
	for _, l := range remove {
		if i := slices.Index(m.Labels, l); i >= 0 {
			m.Labels = slices.Delete(m.Labels, i, i+1)
			removed = append(removed, l)
		}
	}
	if len(added) > 0 {
		s.record(&gmail.History{LabelsAdded: []*gmail.HistoryLabelAdded{{Message: ref, LabelIds: added}}})
	}
	if len(removed) > 0 {
		s.record(&gmail.History{LabelsRemoved: []*gmail.HistoryLabelRemoved{{Message: ref, LabelIds: removed}}})
	}
	return true
}

// Delete removes a message for good, recording history.
func (s *Server) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.msgs, id)
	s.record(&gmail.History{MessagesDeleted: []*gmail.HistoryMessageDeleted{{Message: &gmail.Message{Id: id}}}})
}

// ExpireHistory forgets all history so far, as Gmail does after a while.
func (s *Server) ExpireHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
	s.oldestHistory = s.history + 1
}

// Labels returns a message's current label IDs.
func (s *Server) Labels(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.msgs[id]; ok {
		return slices.Clone(m.Labels)
	}
	return nil
}

// AddLabel creates a user label and returns its ID.
func (s *Server) AddLabel(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLabel(name)
}

func (s *Server) addLabel(name string) string {
	s.labelSeq++
	id := fmt.Sprintf("Label_%d", s.labelSeq)
	s.labels[id] = &gmail.Label{Id: id, Name: name, Type: "user"}
	return id
}

// RenameLabel changes a label's name; its ID stays the same.
func (s *Server) RenameLabel(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.labels[id]; ok {
		l.Name = name
	}
}

// DeleteLabel deletes a user label and takes it off every message.
func (s *Server) DeleteLabel(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.labels, id)
	for _, mid := range s.order {
		s.modify(mid, nil, []string{id})
	}
}

// Messages returns a copy of every stored message, oldest first.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, 0, len(s.order))
	for _, id := range s.order {
		if m, ok := s.msgs[id]; ok {
			out = append(out, *m)
		}
	}
	return out
}

// LabelName returns a label's name, or "".
func (s *Server) LabelName(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.labels[id]; ok {
		return l.Name
	}
	return ""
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

const prefix = "/gmail/v1/users/me/"

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A request whose client gave up while it waited for the lock is not
	// applied. Otherwise it could land after a later run had already
	// checked for it, which tests then see as a duplicate.
	if r.Context().Err() != nil {
		return
	}
	if s.fault != nil {
		if code, reason := s.fault(r); code != 0 {
			apiError(w, code, reason)
			return
		}
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == prefix+"profile":
		writeJSON(w, map[string]any{"emailAddress": "me@example.com", "historyId": strconv.FormatUint(s.history, 10)})
	case r.Method == http.MethodGet && path == prefix+"labels":
		var ls []*gmail.Label
		for _, l := range s.labels {
			ls = append(ls, l)
		}
		writeJSON(w, map[string]any{"labels": ls})
	case r.Method == http.MethodPost && path == prefix+"labels":
		var l gmail.Label
		_ = json.NewDecoder(r.Body).Decode(&l)
		for _, x := range s.labels {
			if x.Name == l.Name {
				apiError(w, http.StatusConflict, "duplicate")
				return
			}
		}
		id := s.addLabel(l.Name)
		writeJSON(w, s.labels[id])
	case r.Method == http.MethodGet && path == prefix+"history":
		s.historyList(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(path, prefix+"messages/") && strings.HasSuffix(path, "/modify"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, prefix+"messages/"), "/modify")
		var req gmail.ModifyMessageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !s.modify(id, req.AddLabelIds, req.RemoveLabelIds) {
			apiError(w, http.StatusNotFound, "notFound")
			return
		}
		s.Modified++
		writeJSON(w, map[string]any{"id": id, "labelIds": s.msgs[id].Labels})
	case r.Method == http.MethodGet && path == prefix+"messages":
		s.list(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(path, prefix+"messages/"):
		m, ok := s.msgs[strings.TrimPrefix(path, prefix+"messages/")]
		if !ok {
			apiError(w, http.StatusNotFound, "notFound")
			return
		}
		writeJSON(w, map[string]any{"id": m.ID, "labelIds": m.Labels, "raw": base64.URLEncoding.EncodeToString(m.Raw)})
	case r.Method == http.MethodPost && path == "/upload"+prefix+"messages/import":
		if id := s.upload(w, r); id != "" {
			s.Imported = append(s.Imported, id)
		}
	case r.Method == http.MethodPost && path == "/upload"+prefix+"messages":
		s.upload(w, r) // messages.insert
	default:
		apiError(w, http.StatusNotFound, "no fake for "+r.Method+" "+path)
	}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	spamTrash := q.Get("includeSpamTrash") == "true"
	var want string
	if v, ok := strings.CutPrefix(q.Get("q"), "rfc822msgid:"); ok {
		want = v
	}
	var ids []string
	for i := len(s.order) - 1; i >= 0; i-- {
		m, ok := s.msgs[s.order[i]]
		if !ok {
			continue
		}
		if !spamTrash && (slices.Contains(m.Labels, "SPAM") || slices.Contains(m.Labels, "TRASH")) {
			continue
		}
		if strings.Contains(q.Get("q"), "-in:drafts") && slices.Contains(m.Labels, "DRAFT") {
			continue
		}
		if strings.Contains(q.Get("q"), "-in:chats") && slices.Contains(m.Labels, "CHAT") {
			continue
		}
		if want != "" && strings.Trim(messageID(m.Raw), "<>") != want {
			continue
		}
		ids = append(ids, m.ID)
	}
	size, _ := strconv.Atoi(q.Get("maxResults"))
	if size <= 0 {
		size = 100
	}
	if s.PageSize > 0 && s.PageSize < size {
		size = s.PageSize
	}
	start, _ := strconv.Atoi(q.Get("pageToken"))
	end := min(start+size, len(ids))
	out := map[string]any{}
	var page []map[string]string
	for _, id := range ids[start:end] {
		page = append(page, map[string]string{"id": id, "threadId": s.msgs[id].Thread})
	}
	if len(page) > 0 {
		out["messages"] = page
	}
	if end < len(ids) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, out)
}

func (s *Server) historyList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	start, err := strconv.ParseUint(q.Get("startHistoryId"), 10, 64)
	if err != nil {
		apiError(w, http.StatusBadRequest, "invalidArgument")
		return
	}
	if start+1 < s.oldestHistory {
		apiError(w, http.StatusNotFound, "notFound")
		return
	}
	var recs []*gmail.History
	for _, h := range s.records {
		if h.Id > start {
			recs = append(recs, h)
		}
	}
	size := 100
	if s.PageSize > 0 {
		size = s.PageSize
	}
	from, _ := strconv.Atoi(q.Get("pageToken"))
	end := min(from+size, len(recs))
	out := map[string]any{"historyId": strconv.FormatUint(s.history, 10)}
	if end > from {
		out["history"] = recs[from:end]
	}
	if end < len(recs) {
		out["nextPageToken"] = strconv.Itoa(end)
	}
	writeJSON(w, out)
}

// upload stores an uploaded message and returns its ID, or answers with an
// error and returns "".
func (s *Server) upload(w http.ResponseWriter, r *http.Request) string {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		apiError(w, http.StatusBadRequest, "badContentType")
		return ""
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	meta, err := mr.NextPart()
	if err != nil {
		apiError(w, http.StatusBadRequest, "noMetadata")
		return ""
	}
	var m gmail.Message
	_ = json.NewDecoder(meta).Decode(&m)
	body, err := mr.NextPart()
	if err != nil {
		apiError(w, http.StatusBadRequest, "noBody")
		return ""
	}
	raw, err := io.ReadAll(body)
	if err == nil {
		// Read to the closing boundary: a cut-off upload has no end.
		_, err = mr.NextPart()
		if err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		// The upload was cut off (the client gave up); store nothing.
		apiError(w, http.StatusBadRequest, "incompleteUpload")
		return ""
	}
	for _, l := range m.LabelIds {
		if _, ok := s.labels[l]; !ok {
			apiError(w, http.StatusBadRequest, "invalidLabel "+l)
			return ""
		}
	}
	if m.ThreadId != "" && s.msgs[m.ThreadId] == nil {
		apiError(w, http.StatusNotFound, "notFound")
		return ""
	}
	id := s.add(raw, m.LabelIds)
	if m.ThreadId != "" {
		s.msgs[id].Thread = m.ThreadId
	}
	writeJSON(w, map[string]string{"id": id, "threadId": s.msgs[id].Thread})
	return id
}

func messageID(raw []byte) string {
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(m.Header.Get("Message-Id"))
}
