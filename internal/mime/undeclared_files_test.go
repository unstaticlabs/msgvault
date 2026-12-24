package mime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUndeclaredFilesSkipDefaultTextParts(t *testing.T) {
	const headers = "From: a@example.test\r\nTo: b@example.test\r\nMIME-Version: 1.0\r\n"
	for name, tc := range map[string]struct {
		raw  string
		want []string
	}{
		"body without type": {headers + "\r\ntext\r\n", nil},
		"part without type": {headers + "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\n\r\ntext\r\n" +
			"--m\r\nContent-Type: application/pdf\r\n\r\npdf\r\n--m--\r\n", []string{"application/pdf"}},
	} {
		t.Run(name, func(t *testing.T) {
			parsed, err := Parse([]byte(tc.raw))
			require.NoError(t, err)
			var types []string
			for _, file := range parsed.UndeclaredFiles {
				types = append(types, file.ContentType)
			}
			assert.Equal(t, tc.want, types)
		})
	}
}

func TestUndeclaredFilesKeepPartsMarkedAsFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		disposition, want string
	}{
		"attachment with name":    {`attachment; filename="a.bin"`, "a.bin"},
		"attachment without name": {"attachment", ""},
		"uppercase":               {`ATTACHMENT; FILENAME="a.bin"`, "a.bin"},
		"malformed":               {"attachment; =", ""},
		"encoded name":            {`attachment; filename="=?utf-8?q?=C3=A9t=C3=A9.bin?="`, "été.bin"},
		"extended name":           {"attachment; filename*=utf-8''%C3%A9t%C3%A9.bin", "été.bin"},
		"inline with name":        {`inline; filename="a.bin"`, "a.bin"},
	} {
		t.Run(name, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			parsed, err := Parse([]byte("From: a@example.test\r\nMIME-Version: 1.0\r\n" +
				"Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\n\r\ntext\r\n" +
				"--m\r\nContent-Disposition: inline\r\n\r\nmore text\r\n" +
				"--m\r\nContent-Disposition: " + tc.disposition + "\r\nContent-Transfer-Encoding: base64\r\n\r\nZm91cg==\r\n--m--\r\n"))
			require.NoError(err)
			require.Len(parsed.UndeclaredFiles, 1)
			file := parsed.UndeclaredFiles[0]
			assert.Equal(tc.want, file.Filename)
			assert.Equal("application/octet-stream", file.ContentType)
			assert.Equal("four", string(file.Content))
		})
	}
}
