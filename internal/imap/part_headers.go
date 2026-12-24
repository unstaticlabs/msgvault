package imap

import (
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/textproto"
	"strings"
)

// maxHeaderLine is the RFC 5322 limit for one line, without CRLF.
const maxHeaderLine = 998

// createPart writes a MIME part whose header lines respect maxHeaderLine. A
// header read from another message arrives unfolded, so a copy folds it again.
func createPart(writer *multipart.Writer, header textproto.MIMEHeader) (io.Writer, error) {
	folded := maps.Clone(header)
	for name, values := range header {
		lines := make([]string, len(values))
		for i, value := range values {
			lines[i] = value
			if len(name)+len(": ")+len(value) > maxHeaderLine {
				lines[i] = foldParameters(value)
			}
		}
		folded[name] = lines
	}
	part, err := writer.CreatePart(folded)
	if err != nil {
		return nil, fmt.Errorf("create MIME part: %w", err)
	}
	return part, nil
}

// foldParameters starts a new line before each parameter of a header value.
// Quoted text stays on one line.
func foldParameters(value string) string {
	var folded strings.Builder
	quoted, escaped := false, false
	for i := range len(value) {
		folded.WriteByte(value[i])
		switch {
		case escaped:
			escaped = false
		case quoted && value[i] == '\\':
			escaped = true
		case value[i] == '"':
			quoted = !quoted
		case !quoted && value[i] == ';' && strings.HasPrefix(value[i+1:], " "):
			folded.WriteString("\r\n")
		}
	}
	return folded.String()
}

// formatNamedMediaType formats value with a file name in the parameter key. A
// name that does not fit on one line is split into RFC 2231 continuations.
func formatNamedMediaType(value string, params map[string]string, key, name string) string {
	params = maps.Clone(params)
	if params == nil {
		params = map[string]string{}
	}
	if name != "" {
		params[key] = name
	}
	formatted := mime.FormatMediaType(value, params)
	if len("Content-Disposition: ")+len(formatted) <= maxHeaderLine {
		return formatted
	}
	delete(params, key)
	var split strings.Builder
	split.WriteString(mime.FormatMediaType(value, params))
	var section strings.Builder
	section.WriteString("utf-8''")
	index := 0
	flush := func() {
		fmt.Fprintf(&split, "; %s*%d*=%s", key, index, section.String())
		section.Reset()
		index++
	}
	for _, char := range name {
		encoded := percentEncode(string(char))
		if section.Len()+len(encoded) > 60 {
			flush()
		}
		section.WriteString(encoded)
	}
	flush()
	return split.String()
}

func percentEncode(value string) string {
	var encoded strings.Builder
	for i := range len(value) {
		char := value[i]
		if char >= '0' && char <= '9' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || strings.IndexByte("-._", char) >= 0 {
			encoded.WriteByte(char)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", char)
		}
	}
	return encoded.String()
}
