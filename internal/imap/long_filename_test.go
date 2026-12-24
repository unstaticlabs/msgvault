package imap

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForwardKeepsLongFilenames(t *testing.T) {
	for label, name := range map[string]string{
		"non-Latin": strings.Repeat("報告書", 100) + ".pdf",
		"mixed":     strings.Repeat("a é; \"x\" 'y' 100%25 😀", 60) + ".pdf",
		"ASCII":     strings.Repeat("long name; ", 120) + "x.pdf",
		"no space":  strings.Repeat("a", 1500) + ".pdf",
		"short":     "résumé.pdf",
	} {
		t.Run(label, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			check := func(draft ReplyDraft, step string) {
				t.Helper()
				require.Len(draft.Parsed.Attachments, 1, step)
				assert.Equal(name, draft.Parsed.Attachments[0].Filename, step)
				assert.Equal("one", string(draft.Parsed.Attachments[0].Content), step)
				for line := range bytes.SplitSeq(draft.Raw, []byte("\r\n")) {
					assert.LessOrEqual(len(line), 998, step)
				}
			}
			draft, err := BuildForward(ForwardOptions{
				From: "sender@example.test", To: []string{"to@example.test"},
				Attachments: []ForwardAttachment{{Filename: name, ContentType: "application/pdf", Content: []byte("one")}},
			}, time.Now(), "forward@example.test")
			require.NoError(err)
			check(draft, "forward")
			edited, err := BuildIMAPDraftReplacement(draft.Raw, "new note", time.Now(), "")
			require.NoError(err)
			check(edited, "edited note")
			copied, err := EditDraftAttachments(edited, nil, nil)
			require.NoError(err)
			check(copied, "copied parts")
		})
	}
}
