package scanner

import (
	"bytes"
	"fmt"

	"testing"
)

func pdfTrailerFixture(dictionary, kind string) []byte {
	data := []byte("%PDF-1.7\n1 0 obj\n<< /Title (Real Title) >>\nendobj\n")
	offset := len(data)
	if kind == "table" {
		data = append(data, "xref\n0 1\n0000000000 65535 f \ntrailer\n"...)
		data = append(data, dictionary...)
	} else {
		data = fmt.Appendf(data, "2 0 obj\n%s\nstream\n", dictionary)
		// The dictionary remains readable even when the xref stream has filters.
		data = append(data, "binary /Encrypt 9 0 R\nendstream\nendobj"...)
	}
	return fmt.Appendf(data, "\nstartxref\n%d\n%%%%EOF\n", offset)
}

func TestPDFDocumentEncrypted(t *testing.T) {
	for _, kind := range []string{"table", "stream"} {
		for _, tc := range []struct {
			name      string
			entries   string
			encrypted bool
		}{
			{"absent", "", false},
			{"reference", "/Encrypt 9 0 R", true},
			{"direct dictionary", "/Encrypt << /Filter /Standard /V 1 >>", true},
			{"null", "/Encrypt null", false},
			{"escaped name", "/Encr#79pt 9 0 R", true},
			{"comments between reference tokens", "/Encrypt % comment\n9 % comment\r0 % comment\r\nR", true},
			{"comment", "% /Encrypt 9 0 R\n", false},
			{"literal string", "/Note (text \\( /Encrypt 9 0 R \\) with (nesting))", false},
			{"nested dictionary", "/Custom << /Encrypt 9 0 R >>", false},
			{"array", "/Custom [ /Encrypt 9 0 R (text) << /Encrypt 7 0 R >> ]", false},
			{"hex string", "/ID [<2f456e6372797074203920302052><00>]", false},
			{"prefix name", "/EncryptMetadata false", false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				data := pdfTrailerFixture("<< /Size 3 /Type /XRef /W [1 2 1] /Filter /FlateDecode "+tc.entries+" >>", kind)
				got, err := pdfDocumentEncrypted(bytes.NewReader(data), int64(len(data)))
				if err != nil || got != tc.encrypted {
					t.Fatalf("encrypted = %v, err = %v; want %v", got, err, tc.encrypted)
				}
			})
		}
	}
}

func TestPDFDocumentEncryptedSharedAndCyclicSections(t *testing.T) {
	for _, cyclic := range []bool{false, true} {
		data := []byte("%PDF-1.7\n")
		first := len(data)
		entries := ""
		if cyclic {
			entries = fmt.Sprintf("/Prev %d", first)
		}
		data = fmt.Appendf(data, "xref\n0 1\n0000000000 65535 f \ntrailer\n<< /Size 3 %s >>\n", entries)
		stream := len(data)
		data = fmt.Appendf(data, "2 0 obj\n<< /Type /XRef /Size 3 /Prev %d >>\nstream\n\nendstream\nendobj\n", first)
		last := len(data)
		data = fmt.Appendf(data, "xref\n0 1\n0000000000 65535 f \ntrailer\n<< /Size 3 /Prev %d /XRefStm %d >>\nstartxref\n%d\n%%%%EOF\n", first, stream, last)
		got, err := pdfDocumentEncrypted(bytes.NewReader(data), int64(len(data)))
		if got || (err != nil) != cyclic {
			t.Fatalf("cyclic=%t: encrypted=%t, err=%v", cyclic, got, err)
		}
	}
}
