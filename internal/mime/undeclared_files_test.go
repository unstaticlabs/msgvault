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
