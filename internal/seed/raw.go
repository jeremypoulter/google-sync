package seed

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
	"time"
)

const invite = `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//GMigrate//seed-test//EN
METHOD:REQUEST
BEGIN:VEVENT
UID:gmigrate-seed-G14@example.com
DTSTAMP:20250314T093000Z
DTSTART:20250320T140000Z
DTEND:20250320T150000Z
SUMMARY:G14 Seed invitation
ORGANIZER:mailto:%s
ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:%s
END:VEVENT
END:VCALENDAR
`

// Raw builds the RFC 822 message for the mailbox of account. thread holds
// the Message-IDs of the emails before it in its thread, oldest first.
func (e Email) Raw(account string, thread []string) []byte {
	from, to := Outsider, account
	if e.Sent {
		from, to = to, from
	}
	body := e.Body
	if body == "" {
		body = "Seed email " + e.ID + " for testing GMigrate.\n"
	}

	var b bytes.Buffer
	header := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	header("Message-ID", "<"+e.MessageID()+">")
	header("Date", e.Date.Format(time.RFC1123Z))
	header("From", "<"+from+">")
	header("To", "<"+to+">")
	header("Subject", mime.BEncoding.Encode("utf-8", e.Subject))
	if len(thread) > 0 {
		header("In-Reply-To", "<"+thread[len(thread)-1]+">")
		header("References", "<"+strings.Join(thread, ">\r\n <")+">")
	}
	header("MIME-Version", "1.0")

	if len(e.Attachments) == 0 && !e.Invite {
		header("Content-Type", "text/plain; charset=utf-8")
		header("Content-Transfer-Encoding", "base64")
		b.WriteString("\r\n")
		writeBase64(&b, []byte(body))
		return b.Bytes()
	}

	mw := multipart.NewWriter(&b)
	must(mw.SetBoundary("gmigrate-seed-" + e.ID))
	kind := "mixed"
	if e.Invite {
		kind = "alternative"
	}
	header("Content-Type", fmt.Sprintf("multipart/%s; boundary=%q", kind, mw.Boundary()))
	b.WriteString("\r\n")
	part := func(contentType, disposition string, content []byte) {
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", contentType)
		h.Set("Content-Transfer-Encoding", "base64")
		if disposition != "" {
			h.Set("Content-Disposition", disposition)
		}
		w, err := mw.CreatePart(h)
		must(err)
		writeBase64(w, content)
	}
	part("text/plain; charset=utf-8", "", []byte(body))
	if e.Invite {
		ics := strings.ReplaceAll(fmt.Sprintf(invite, Outsider, account), "\n", "\r\n")
		part("text/calendar; charset=utf-8; method=REQUEST", "", []byte(ics))
	}
	for _, a := range e.Attachments {
		part(a.Type, mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}), a.Content)
	}
	must(mw.Close())
	return b.Bytes()
}

// writeBase64 writes content in base64 lines of 76 characters.
func writeBase64(w io.Writer, content []byte) {
	const perLine = 57
	line := make([]byte, 0, 78)
	for len(content) > 0 {
		n := min(perLine, len(content))
		line = base64.StdEncoding.AppendEncode(line[:0], content[:n])
		_, err := w.Write(append(line, '\r', '\n'))
		must(err)
		content = content[n:]
	}
}
