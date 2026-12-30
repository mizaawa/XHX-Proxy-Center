package raccoonoauth

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func buildZipFixture(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range files {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func pdfFixture() []byte {
	content := "BT /F1 24 Tf 72 720 Td (Hello PDF document 123) Tj ET"
	return []byte("%PDF-1.4\n1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n4 0 obj\n<< /Length " +
		itoa(len(content)) + " >>\nstream\n" + content + "\nendstream\nendobj\n%%EOF\n")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

func TestExtractDocumentTextFormats(t *testing.T) {
	pdfText, err := extractDocumentText("application/pdf", "sample.pdf", pdfFixture())
	if err != nil || !strings.Contains(pdfText, "Hello PDF document 123") {
		t.Fatalf("pdf extraction failed: %v %q", err, pdfText)
	}

	docx := buildZipFixture(t, map[string]string{
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Hello DOCX</w:t></w:r></w:p><w:p><w:r><w:t>Second line 中文</w:t></w:r></w:p></w:body></w:document>`,
	})
	docxText, err := extractDocumentText(docxContentType, "sample.docx", docx)
	if err != nil || !strings.Contains(docxText, "Hello DOCX") || !strings.Contains(docxText, "Second line 中文") {
		t.Fatalf("docx extraction failed: %v %q", err, docxText)
	}

	xlsx := buildZipFixture(t, map[string]string{
		"xl/sharedStrings.xml": `<?xml version="1.0" encoding="UTF-8"?><sst><si><t>Name</t></si><si><t>Alice</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<?xml version="1.0" encoding="UTF-8"?><worksheet><sheetData>` +
			`<row r="1"><c r="A1" t="s"><v>0</v></c></row>` +
			`<row r="2"><c r="A2" t="s"><v>1</v></c><c r="B2"><v>42</v></c></row>` +
			`</sheetData></worksheet>`,
	})
	xlsxText, err := extractDocumentText(xlsxContentType, "sample.xlsx", xlsx)
	if err != nil || !strings.Contains(xlsxText, "Name") || !strings.Contains(xlsxText, "Alice\t42") {
		t.Fatalf("xlsx extraction failed: %v %q", err, xlsxText)
	}

	pptx := buildZipFixture(t, map[string]string{
		"ppt/slides/slide1.xml": `<?xml version="1.0" encoding="UTF-8"?><p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Slide title</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:sld>`,
	})
	pptxText, err := extractDocumentText(pptxContentType, "sample.pptx", pptx)
	if err != nil || !strings.Contains(pptxText, "Slide title") {
		t.Fatalf("pptx extraction failed: %v %q", err, pptxText)
	}
}

func TestExtractDocumentTextRejectsBadInput(t *testing.T) {
	if _, err := extractDocumentText("application/pdf", "bad.pdf", []byte("not a pdf")); err == nil {
		t.Fatal("invalid PDF accepted")
	}
	if _, err := extractDocumentText(docxContentType, "bad.docx", []byte("PK\x03\x04broken")); err == nil {
		t.Fatal("invalid DOCX accepted")
	}
	if _, err := extractDocumentText(docxContentType, "empty.docx", buildZipFixture(t, map[string]string{"word/document.xml": `<w:document xmlns:w="x"><w:body></w:body></w:document>`})); err == nil {
		t.Fatal("DOCX without text accepted")
	}
}

func TestPrepareChatAttachmentsInlinesExtractedDocuments(t *testing.T) {
	docx := buildZipFixture(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Quarterly report token 9KQ2</w:t></w:r></w:p></w:body></w:document>`,
	})
	data := "data:" + docxContentType + ";base64," + base64.StdEncoding.EncodeToString(docx)
	raw := attachmentRequest(data, "", "user")
	out, err := PrepareChatAttachments(raw)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, part := range decoded.Messages[0].Content {
		if part.Type == "text" && strings.Contains(part.Text, "Attached document: sample.txt") && strings.Contains(part.Text, "Quarterly report token 9KQ2") {
			found = true
		}
	}
	if !found {
		t.Fatalf("docx was not inlined: %s", string(out))
	}
	if strings.Contains(string(out), "file_data") {
		t.Fatal("file_data remained after inlining")
	}
	// Extracted documents are rejected in non-user messages.
	if _, err := PrepareChatAttachments(attachmentRequest(data, "", "system")); err == nil {
		t.Fatal("document promoted into system message")
	}
}

func TestPrepareRequestBinaryDocumentsAcrossProtocols(t *testing.T) {
	docx := buildZipFixture(t, map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Protocol bridge token ZX81</w:t></w:r></w:p></w:body></w:document>`,
	})
	encoded := base64.StdEncoding.EncodeToString(docx)
	cases := map[string]string{
		"chat":      `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"filename":"report.docx","file_data":"data:` + docxContentType + `;base64,` + encoded + `"}}]}]}`,
		"responses": `{"model":"m","input":[{"role":"user","content":[{"type":"input_file","filename":"report.docx","file_data":"data:` + docxContentType + `;base64,` + encoded + `"}]}]}`,
		"anthropic": `{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"` + docxContentType + `","data":"` + encoded + `"},"title":"report.docx"}]}]}`,
	}
	for protocol, raw := range cases {
		t.Run(protocol, func(t *testing.T) {
			prepared, err := PrepareRequest(protocol, []byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			body := string(prepared.Body)
			if !strings.Contains(body, "Attached document:") || !strings.Contains(body, "Protocol bridge token ZX81") {
				t.Fatalf("document not converted: %s", body)
			}
			if strings.Contains(body, "file_data") || strings.Contains(body, `"type":"document"`) || strings.Contains(body, `"type":"input_file"`) {
				t.Fatalf("binary document part remained: %s", body)
			}
		})
	}
}
