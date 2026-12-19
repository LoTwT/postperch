package plugins

import (
	"testing"

	imap "github.com/emersion/go-imap/v2"
)

// FuzzExtractPlainTextFromHTML verifies the HTML tokenizer plain-text extractor never panics
// on arbitrary untrusted email HTML inputs.
func FuzzExtractPlainTextFromHTML(f *testing.F) {
	f.Add("<html><body><p>Hello <b>world</b></p><script>evil()</script><img src='http://x/t.gif'/></body></html>")
	f.Add("<div><style>a{b:c}</style>Line 1<br>Line 2</div>")
	f.Add("<<<<<>>>><script>unclosed")
	f.Add("")

	f.Fuzz(func(t *testing.T, data string) {
		if len(data) > 64*1024 {
			data = data[:64*1024]
		}
		out := extractPlainTextFromHTML(data)
		_ = truncateUTF8Plain(out, DefaultIMAPMaxBodyBytes)
	})
}

// FuzzInspectBodyStructure verifies iterative BODYSTRUCTURE traversal never panics or overflows
// the stack on arbitrary nested/wide multipart structures.
func FuzzInspectBodyStructure(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5})
	f.Add([]byte{255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, spec []byte) {
		if len(spec) == 0 {
			res := inspectBodyStructure(nil)
			if res.preferredTextPart() != nil || !res.degraded {
				t.Fatal("nil bodystructure must degrade and not yield a text part")
			}
			return
		}
		var root imap.BodyStructure = &imap.BodyStructureSinglePart{
			Type:    "text",
			Subtype: "plain",
			Size:    uint32(spec[0]) * 1024,
		}
		maxSteps := len(spec)
		if maxSteps > 40 {
			maxSteps = 40
		}
		for i := 1; i < maxSteps; i++ {
			b := spec[i]
			switch b % 3 {
			case 0:
				root = &imap.BodyStructureMultiPart{
					Children: []imap.BodyStructure{root},
					Subtype:  "mixed",
				}
			case 1:
				sib := &imap.BodyStructureSinglePart{
					Type:    "application",
					Subtype: "pdf",
					Size:    uint32(b) * 100,
					Extended: &imap.BodyStructureSinglePartExt{
						Disposition: &imap.BodyStructureDisposition{
							Value:  "attachment",
							Params: map[string]string{"filename": "f.pdf"},
						},
					},
				}
				root = &imap.BodyStructureMultiPart{
					Children: []imap.BodyStructure{root, sib},
					Subtype:  "mixed",
				}
			case 2:
				sib := &imap.BodyStructureSinglePart{
					Type:    "text",
					Subtype: "html",
					Size:    uint32(b) * 16,
				}
				root = &imap.BodyStructureMultiPart{
					Children: []imap.BodyStructure{sib, root},
					Subtype:  "alternative",
				}
			}
		}
		res := inspectBodyStructure(root)
		if len(res.attachments) > MaxIMAPAttachmentsPerMessage {
			t.Fatalf("attachments exceeded cap: %d > %d", len(res.attachments), MaxIMAPAttachmentsPerMessage)
		}
	})
}

// FuzzDecodeMIMEFilename verifies RFC 2231 / RFC 2047 filename decoding never panics and always
// enforces MaxIMAPAttachmentFilenameBytes.
func FuzzDecodeMIMEFilename(f *testing.F) {
	f.Add("report.pdf")
	f.Add("=?UTF-8?B?5oql5ZGK?=.pdf")
	f.Add("UTF-8''%E6%8A%A5%E5%91%8A.pdf")
	f.Add("ISO-8859-1''%E9%E0.txt")

	f.Fuzz(func(t *testing.T, raw string) {
		got := decodeMIMEFilename(raw)
		if len(got) > MaxIMAPAttachmentFilenameBytes {
			t.Fatalf("decoded filename exceeded cap: %d > %d", len(got), MaxIMAPAttachmentFilenameBytes)
		}
	})
}
