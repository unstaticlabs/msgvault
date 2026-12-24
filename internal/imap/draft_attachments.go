package imap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	msgmime "go.kenn.io/msgvault/internal/mime"
)

// ErrDraftAttachmentFixed means a part cannot be taken out of a draft on its
// own, such as an inline image inside the formatted body.
var ErrDraftAttachmentFixed = errors.New("part is not a separate attachment of the draft")

// EditDraftAttachments removes the attachments with the given MIME part keys
// from a rendered draft and appends add. Every part that stays, the body
// included, keeps its bytes. A draft without a multipart/mixed root gets one,
// with its content as the first part.
func EditDraftAttachments(draft ReplyDraft, remove []string, add []ForwardAttachment) (ReplyDraft, error) {
	for _, attachment := range add {
		if err := ValidateForwardAttachment(attachment); err != nil {
			return ReplyDraft{}, err
		}
	}
	message, err := mail.ReadMessage(bytes.NewReader(draft.Raw))
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("read draft headers: %w", err)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	mediaType, params, _ := mime.ParseMediaType(message.Header.Get("Content-Type"))
	removed := 0
	if mediaType == "multipart/mixed" && params["boundary"] != "" {
		reader := multipart.NewReader(message.Body, params["boundary"])
		for index := 1; ; index++ {
			part, err := reader.NextRawPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return ReplyDraft{}, fmt.Errorf("read draft part: %w", err)
			}
			if index > 1 && slices.Contains(remove, "mime:"+strconv.Itoa(index)) {
				removed++
				continue
			}
			if err := copyMIMEPart(writer, part.Header, part); err != nil {
				return ReplyDraft{}, err
			}
		}
	} else {
		header := textproto.MIMEHeader{}
		for name, values := range message.Header {
			if strings.HasPrefix(name, "Content-") {
				header[name] = values
			}
		}
		if err := copyMIMEPart(writer, header, message.Body); err != nil {
			return ReplyDraft{}, err
		}
	}
	if removed != len(remove) {
		return ReplyDraft{}, ErrDraftAttachmentFixed
	}
	for _, attachment := range add {
		if err := writeBinaryPart(writer, attachment); err != nil {
			return ReplyDraft{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return ReplyDraft{}, fmt.Errorf("close draft MIME: %w", err)
	}

	var raw bytes.Buffer
	writeHeadersWithoutContent(&raw, draft.Raw)
	writeMixedContentHeaders(&raw, writer.Boundary())
	raw.Write(body.Bytes())
	edited, err := parseRenderedDraft(&raw)
	if err != nil {
		return ReplyDraft{}, err
	}
	if want := len(draft.Parsed.Attachments) - removed + len(add); len(edited.Parsed.Attachments) != want {
		return ReplyDraft{}, fmt.Errorf("draft MIME attachment count mismatch: emitted %d, expected %d", len(edited.Parsed.Attachments), want)
	}
	for _, attachment := range add {
		if !slices.ContainsFunc(edited.Parsed.Attachments, func(part msgmime.Attachment) bool {
			return part.Filename == attachment.Filename && bytes.Equal(part.Content, attachment.Content)
		}) {
			return ReplyDraft{}, errors.New("draft MIME does not keep the bytes of an archived attachment")
		}
	}
	return edited, nil
}

func copyMIMEPart(writer *multipart.Writer, header textproto.MIMEHeader, content io.Reader) error {
	created, err := createPart(writer, header)
	if err != nil {
		return fmt.Errorf("create draft part: %w", err)
	}
	if _, err := io.Copy(created, content); err != nil {
		return fmt.Errorf("copy draft part: %w", err)
	}
	return nil
}

// writeHeadersWithoutContent copies a rendered draft's header fields, folding
// included, except the Content-* fields that describe its body.
func writeHeadersWithoutContent(dst *bytes.Buffer, raw []byte) {
	header, _, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	keep := true
	for line := range bytes.SplitSeq(header, []byte("\r\n")) {
		if len(line) > 0 && line[0] != ' ' && line[0] != '\t' {
			keep = !strings.HasPrefix(strings.ToLower(string(line[:min(len(line), 8)])), "content-")
		}
		if keep {
			dst.Write(line)
			dst.WriteString("\r\n")
		}
	}
}

func writeMixedContentHeaders(dst *bytes.Buffer, boundary string) {
	// An attached message travels as 8bit, so the enclosing part declares it.
	fmt.Fprintf(dst, "Content-Type: multipart/mixed; boundary=%q\r\nContent-Transfer-Encoding: 8bit\r\n\r\n", boundary)
}

// renderMixedTextDraft replaces the plain-text body of a draft that carries
// attachments and no formatted alternative.
func renderMixedTextDraft(envelope plainTextEnvelope, body string, now time.Time, original io.Reader, boundary string) (ReplyDraft, error) {
	content, newBoundary, err := rewriteMixedText(original, boundary, body, false)
	if err != nil {
		return ReplyDraft{}, fmt.Errorf("draft replacement does not support this message; use one plain-text part with attachments: %w", err)
	}
	var raw bytes.Buffer
	if err := writeDraftEnvelope(&raw, envelope, now); err != nil {
		return ReplyDraft{}, err
	}
	writeMixedContentHeaders(&raw, newBoundary)
	raw.Write(content)
	return parseRenderedDraft(&raw)
}
