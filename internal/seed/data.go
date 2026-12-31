// Package seed fills a test account with a fixed set of emails and Drive
// files, so a sync can be checked against data that is known in advance.
// The items follow the G and D series in docs/test-plan.md, and
// docs/seed-data.md lists what a sync should make of them.
//
// Everything here is generated, never random or dependent on today's date:
// two runs, on any machine, make the same content.
package seed

import (
	"archive/zip"
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math/rand/v2"
	"time"
)

// Outsider is the made-up correspondent. example.com is reserved, so
// nothing can ever reach a real person.
const Outsider = "outsider@example.com"

// Attachment is a file attached to an email.
type Attachment struct {
	Name, Type string
	Content    []byte
}

// Email is one message to put in the mailbox.
type Email struct {
	ID      string // unique, e.g. "G05-2"; its Message-ID is built from it
	Subject string
	Date    time.Time
	Body    string
	Sent    bool // from the test account to Outsider, rather than received
	// Labels are Gmail system label IDs or user label names.
	Labels      []string
	ReplyTo     string // ID of the email this one answers, in the same thread
	Attachments []Attachment
	Invite      bool // carries a calendar invitation
}

// MessageID is the email's Message-ID header, without angle brackets.
func (e Email) MessageID() string { return "gmigrate-seed-" + e.ID + "@example.com" }

func day(n int) time.Time { return time.Date(2025, time.March, n, 9, 30, 0, 0, time.UTC) }

// Sizes in bytes of the two big items: the attachment on G03, and D06-large.
// Both are above the 16 MB at which uploads are split into chunks.
const (
	LargeAttachment = 20 << 20
	LargeFile       = 100 << 20
)

// Emails returns the emails, in the order they are added. attachment is the
// size of G03's; pass LargeAttachment except in tests.
func Emails(attachment int64) []Email {
	ems := []Email{
		{ID: "G01", Subject: "G01 Plain text", Date: day(1), Labels: []string{"INBOX"}},
		{ID: "G02", Subject: "G02 Three attachments", Date: day(2), Labels: []string{"INBOX"}, Attachments: []Attachment{
			{"G02 document.pdf", typePDF, PDF()},
			{"G02 photo.jpg", typeJPEG, JPEG()},
			{"G02 letter.docx", typeDOCX, DOCX()},
		}},
		{ID: "G03", Subject: "G03 20 MB attachment", Date: day(3), Labels: []string{"INBOX"}, Attachments: []Attachment{
			{"G03 large.bin", typeBinary, bytesOf(noise(3, attachment))},
		}},
	}
	for i := 1; i <= 5; i++ {
		e := Email{ID: fmt.Sprintf("G05-%d", i), Subject: "G05 Thread of five", Date: day(5).Add(time.Duration(i) * time.Hour),
			Labels: []string{"INBOX"}}
		if i > 1 {
			e.Subject = "Re: " + e.Subject
			e.ReplyTo = fmt.Sprintf("G05-%d", i-1)
		}
		if i%2 == 0 {
			e.Sent, e.Labels = true, []string{"SENT"}
		}
		ems = append(ems, e)
	}
	return append(ems,
		Email{ID: "G06", Subject: "G06 Sent mail", Date: day(6), Sent: true, Labels: []string{"SENT"}},
		Email{ID: "G07", Subject: "G07 Nested label", Date: day(7), Labels: []string{"INBOX", "Family/School/2025"}},
		Email{ID: "G08", Subject: "G08 Three labels, starred, important", Date: day(8),
			Labels: []string{"INBOX", "STARRED", "IMPORTANT", "Receipts", "Travel", "To do"}},
		Email{ID: "G09-unread", Subject: "G09 Unread in the Inbox", Date: day(9), Labels: []string{"INBOX", "UNREAD"}},
		Email{ID: "G09-archived", Subject: "G09 Read and archived", Date: day(9).Add(time.Hour)},
		Email{ID: "G10-social", Subject: "G10 Social tab", Date: day(10), Labels: []string{"INBOX", "CATEGORY_SOCIAL"}},
		Email{ID: "G10-promotions", Subject: "G10 Promotions tab", Date: day(10), Labels: []string{"INBOX", "CATEGORY_PROMOTIONS"}},
		Email{ID: "G10-updates", Subject: "G10 Updates tab", Date: day(10), Labels: []string{"INBOX", "CATEGORY_UPDATES"}},
		Email{ID: "G10-forums", Subject: "G10 Forums tab", Date: day(10), Labels: []string{"INBOX", "CATEGORY_FORUMS"}},
		Email{ID: "G11-spam", Subject: "G11 In Spam", Date: day(11), Labels: []string{"SPAM"}},
		Email{ID: "G11-trash", Subject: "G11 In Trash", Date: day(11), Labels: []string{"TRASH"}},
		Email{ID: "G13", Subject: "G13 Café, naïve, 🎉, 你好", Date: day(13), Labels: []string{"INBOX"},
			Body: "Accents: é è ü ñ\nEmoji: 🎉 👩‍👧\nChinese: 你好，世界\n"},
		Email{ID: "G14", Subject: "G14 Calendar invitation", Date: day(14), Labels: []string{"INBOX"}, Invite: true},
		Email{ID: "G16", Subject: "G16 Very old", Date: time.Date(2004, time.April, 1, 12, 0, 0, 0, time.UTC), Labels: []string{"INBOX"}},
	)
}

// Google and other MIME types used by the files.
const (
	typeFolder   = "application/vnd.google-apps.folder"
	typeDoc      = "application/vnd.google-apps.document"
	typeSheet    = "application/vnd.google-apps.spreadsheet"
	typeShortcut = "application/vnd.google-apps.shortcut"
	typePDF      = "application/pdf"
	typeJPEG     = "image/jpeg"
	typeDOCX     = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	typeText     = "text/plain"
	typeBinary   = "application/octet-stream"
)

// File is one Drive file or folder.
type File struct {
	ID     string // unique, stored on the file as appProperties.seedId
	Name   string
	Parent string // ID of the folder it goes in; "" for My Drive
	Type   string // the file's MIME type once in Drive
	// Content is what is uploaded; nil for folders and shortcuts.
	Content func() io.Reader
	// Upload is the content's MIME type if Drive converts it to Type.
	Upload  string
	Target  string // for a shortcut, the ID of the file it points to
	Shared  bool   // shared with the new account before any sync
	Trashed bool
}

// Files returns the files and folders. Each comes after its folder and, for
// a shortcut, after its target. largeFile is the size of D06-large; pass
// LargeFile except in tests.
func Files(largeFile int64) []File {
	fixed := func(b []byte) func() io.Reader { return func() io.Reader { return bytes.NewReader(b) } }
	text := func(s string) func() io.Reader { return fixed([]byte(s + "\n")) }
	return []File{
		{ID: "D00", Name: "GMigrate seed", Type: typeFolder},
		{ID: "D01", Name: "D01 Google Doc", Parent: "D00", Type: typeDoc, Upload: "text/html", Content: text(
			`<html><body><h1>D01 Google Doc</h1><p>First paragraph.</p><p><b>Bold</b> and <i>italic</i>.</p></body></html>`)},
		{ID: "D02", Name: "D02 Google Sheet", Parent: "D00", Type: typeSheet, Upload: "text/csv", Content: text(
			"Item,Amount\nOne,10\nTwo,20\nThree,30\nTotal,=SUM(B2:B4)")},
		{ID: "D06-pdf", Name: "D06 document.pdf", Parent: "D00", Type: typePDF, Content: fixed(PDF())},
		{ID: "D06-jpeg", Name: "D06 photo.jpg", Parent: "D00", Type: typeJPEG, Content: fixed(JPEG())},
		{ID: "D06-large", Name: "D06 large.bin", Parent: "D00", Type: typeBinary, Content: func() io.Reader { return noise(6, largeFile) }},
		{ID: "D07", Name: "D07 Mum's récipes.docx", Parent: "D00", Type: typeDOCX, Content: fixed(DOCX())},
		{ID: "D08-1", Name: "D08 Level 1", Parent: "D00", Type: typeFolder},
		{ID: "D08-1-file", Name: "D08 one.txt", Parent: "D08-1", Type: typeText, Content: text("File in level 1")},
		{ID: "D08-2", Name: "D08 Level 2", Parent: "D08-1", Type: typeFolder},
		{ID: "D08-2-file", Name: "D08 two.txt", Parent: "D08-2", Type: typeText, Content: text("File in level 2")},
		{ID: "D08-3", Name: "D08 Level 3", Parent: "D08-2", Type: typeFolder},
		{ID: "D08-3-file", Name: "D08 three.txt", Parent: "D08-3", Type: typeText, Content: text("File in level 3")},
		{ID: "D08-empty", Name: "D08 Empty folder", Parent: "D00", Type: typeFolder},
		{ID: "D12", Name: "D12 Shortcut to D01", Parent: "D00", Type: typeShortcut, Target: "D01"},
		{ID: "D13", Name: "D13 shared.txt", Parent: "D00", Type: typeText, Shared: true, Content: text("Shared with the new account before the sync")},
		{ID: "D14", Name: "D14 trashed.txt", Parent: "D00", Type: typeText, Trashed: true, Content: text("In the trash")},
	}
}

// noise is n bytes that do not compress and are the same every time.
func noise(seed byte, n int64) io.Reader {
	return io.LimitReader(rand.NewChaCha8([32]byte{seed}), n)
}

func bytesOf(r io.Reader) []byte {
	b, err := io.ReadAll(r)
	must(err)
	return b
}

// must is for writes to memory, which cannot fail.
func must(err error) {
	if err != nil {
		panic(err)
	}
}

// PDF is a one-page document.
func PDF() []byte {
	text := "BT /F1 24 Tf 72 720 Td (GMigrate seed PDF) Tj ET"
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(text), text),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	var offsets []int
	for i, o := range objs {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

// JPEG is a 640x480 colour gradient.
func JPEG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for y := range 480 {
		for x := range 640 {
			img.SetRGBA(x, y, color.RGBA{uint8(x * 255 / 639), uint8(y * 255 / 479), 128, 255})
		}
	}
	var b bytes.Buffer
	must(jpeg.Encode(&b, img, nil))
	return b.Bytes()
}

// DOCX is a one-paragraph Word document. Its parts are stored uncompressed,
// so the bytes do not depend on the Go version's compressor.
func DOCX() []byte {
	const head = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n"
	parts := []struct{ name, xml string }{
		{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`},
		{"_rels/.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`},
		{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>GMigrate seed Word document: crème brûlée</w:t></w:r></w:p></w:body></w:document>`},
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, p := range parts {
		w, err := z.CreateHeader(&zip.FileHeader{Name: p.name, Method: zip.Store})
		must(err)
		_, err = io.WriteString(w, head+p.xml)
		must(err)
	}
	must(z.Close())
	return b.Bytes()
}
