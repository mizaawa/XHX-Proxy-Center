package raccoonoauth

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	maxInlineDocumentBytes = 32 << 20
	maxExtractedTextBytes  = 4 << 20
	docxContentType        = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	xlsxContentType        = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	pptxContentType        = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

func isExtractableDocumentMIME(mimeType string) bool {
	switch mimeType {
	case "application/pdf", docxContentType, xlsxContentType, pptxContentType:
		return true
	}
	return false
}

func documentExtension(filename string) string {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	return strings.TrimPrefix(ext, ".")
}

func looksLikeDocumentPayload(mimeType, filename string, data []byte) (string, bool) {
	if ext := documentExtension(filename); ext == "pdf" || ext == "docx" || ext == "xlsx" || ext == "pptx" {
		switch ext {
		case "pdf":
			return "application/pdf", true
		case "docx":
			return docxContentType, true
		case "xlsx":
			return xlsxContentType, true
		case "pptx":
			return pptxContentType, true
		}
	}
	if len(data) >= 5 && bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf", true
	}
	if len(data) >= 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		switch mimeType {
		case docxContentType, xlsxContentType, pptxContentType:
			return mimeType, true
		}
	}
	return mimeType, false
}

func extractDocumentText(mimeType, filename string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("document is empty")
	}
	if len(data) > maxInlineDocumentBytes {
		return "", errors.New("document exceeds the size limit")
	}
	resolved, ok := looksLikeDocumentPayload(mimeType, filename, data)
	if !ok {
		return "", errors.New("unsupported document format")
	}
	var text string
	var err error
	switch resolved {
	case "application/pdf":
		text, err = extractPDFText(data)
	case docxContentType:
		text, err = extractDOCXText(data)
	case xlsxContentType:
		text, err = extractXLSXText(data)
	case pptxContentType:
		text, err = extractPPTXText(data)
	default:
		return "", errors.New("unsupported document format")
	}
	if err != nil {
		return "", err
	}
	text = normalizeExtractedText(text)
	if strings.TrimSpace(text) == "" {
		return "", errors.New("no extractable text found in document")
	}
	if len(text) > maxExtractedTextBytes {
		text = text[:maxExtractedTextBytes]
		for !utf8.ValidString(text) && len(text) > 0 {
			text = text[:len(text)-1]
		}
	}
	return text, nil
}

func normalizeExtractedText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	blank := 0
	for _, line := range lines {
		line = strings.TrimRightFunc(line, func(r rune) bool { return unicode.IsSpace(r) && r != '\t' })
		if strings.TrimSpace(line) == "" {
			blank++
			if blank > 1 || len(out) == 0 {
				continue
			}
			out = append(out, "")
			continue
		}
		blank = 0
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

func readZipFile(reader *zip.Reader, name string) ([]byte, bool, error) {
	for _, file := range reader.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return nil, true, err
		}
		limited := io.LimitReader(rc, maxInlineDocumentBytes+1)
		data, readErr := io.ReadAll(limited)
		_ = rc.Close()
		if readErr != nil {
			return nil, true, readErr
		}
		if len(data) > maxInlineDocumentBytes {
			return nil, true, errors.New("embedded document part exceeds the size limit")
		}
		return data, true, nil
	}
	return nil, false, nil
}

func newOOXMLReader(data []byte) (*zip.Reader, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("document is not a valid Office Open XML archive")
	}
	return reader, nil
}

// extractWordXMLText collects w:t runs from a WordprocessingML part.
func extractWordXMLText(part []byte) (string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(part))
	var out strings.Builder
	inText := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", errors.New("invalid WordprocessingML content")
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText++
			case "tab":
				_ = out.WriteByte('\t')
			case "br", "cr":
				_ = out.WriteByte('\n')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				if inText > 0 {
					inText--
				}
			case "p":
				_ = out.WriteByte('\n')
			case "tc":
				_ = out.WriteByte('\t')
			case "tr":
				_ = out.WriteByte('\n')
			}
		case xml.CharData:
			if inText > 0 {
				_, _ = out.Write(t)
			}
		}
	}
	return out.String(), nil
}

func extractDOCXText(data []byte) (string, error) {
	reader, err := newOOXMLReader(data)
	if err != nil {
		return "", err
	}
	var parts []string
	for _, name := range []string{"word/document.xml", "word/header1.xml", "word/footer1.xml"} {
		part, ok, readErr := readZipFile(reader, name)
		if readErr != nil {
			return "", readErr
		}
		if !ok {
			continue
		}
		text, parseErr := extractWordXMLText(part)
		if parseErr != nil {
			return "", parseErr
		}
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return "", errors.New("DOCX document has no readable body")
	}
	return strings.Join(parts, "\n"), nil
}

func extractPresentationXMLText(part []byte) (string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(part))
	var out strings.Builder
	inText := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", errors.New("invalid PresentationML content")
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "t":
				inText++
			case "br":
				_ = out.WriteByte('\n')
			case "tab":
				_ = out.WriteByte('\t')
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				if inText > 0 {
					inText--
				}
			case "p":
				_ = out.WriteByte('\n')
			}
		case xml.CharData:
			if inText > 0 {
				_, _ = out.Write(t)
			}
		}
	}
	return out.String(), nil
}

var slideNumberPattern = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

func extractPPTXText(data []byte) (string, error) {
	reader, err := newOOXMLReader(data)
	if err != nil {
		return "", err
	}
	type slideEntry struct {
		index int
		name  string
	}
	slides := make([]slideEntry, 0)
	for _, file := range reader.File {
		if match := slideNumberPattern.FindStringSubmatch(file.Name); match != nil {
			index, _ := strconv.Atoi(match[1])
			slides = append(slides, slideEntry{index: index, name: file.Name})
		}
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].index < slides[j].index })
	if len(slides) == 0 {
		return "", errors.New("PPTX document has no slides")
	}
	var out strings.Builder
	for _, slide := range slides {
		part, ok, readErr := readZipFile(reader, slide.name)
		if readErr != nil {
			return "", readErr
		}
		if !ok {
			continue
		}
		text, parseErr := extractPresentationXMLText(part)
		if parseErr != nil {
			return "", parseErr
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if out.Len() > 0 {
			_, _ = out.WriteString("\n\n")
		}
		fmt.Fprintf(&out, "[Slide %d]\n%s", slide.index, strings.TrimSpace(text))
	}
	return out.String(), nil
}

func parseSharedStrings(data []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var stringsList []string
	var current strings.Builder
	inItem, inText := false, 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New("invalid XLSX shared strings")
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inItem = true
				current.Reset()
			case "t":
				if inItem {
					inText++
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "t":
				if inText > 0 {
					inText--
				}
			case "si":
				if inItem {
					stringsList = append(stringsList, current.String())
					inItem = false
					inText = 0
				}
			}
		case xml.CharData:
			if inText > 0 {
				_, _ = current.Write(t)
			}
		}
	}
	return stringsList, nil
}

func extractWorksheetText(part []byte, shared []string) (string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(part))
	var out strings.Builder
	var row []string
	var cellType string
	var cellValue strings.Builder
	var inlineText strings.Builder
	inValue, inInline, inInlineText := false, false, 0
	flushRow := func() {
		if len(row) == 0 {
			return
		}
		_, _ = out.WriteString(strings.Join(row, "\t"))
		_ = out.WriteByte('\n')
		row = row[:0]
	}
	flushCell := func() {
		value := ""
		if inInline || cellType == "inlineStr" {
			value = inlineText.String()
		} else {
			value = strings.TrimSpace(cellValue.String())
			switch cellType {
			case "s":
				if index, err := strconv.Atoi(value); err == nil && index >= 0 && index < len(shared) {
					value = shared[index]
				}
			case "b":
				switch value {
				case "1":
					value = "TRUE"
				case "0":
					value = "FALSE"
				}
			}
		}
		value = strings.ReplaceAll(value, "\r\n", " ")
		value = strings.ReplaceAll(value, "\n", " ")
		row = append(row, value)
		cellType = ""
		cellValue.Reset()
		inlineText.Reset()
		inValue = false
		inInline = false
		inInlineText = 0
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", errors.New("invalid XLSX worksheet")
		}
		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				row = row[:0]
			case "c":
				cellType = ""
				for _, attr := range t.Attr {
					if attr.Name.Local == "t" {
						cellType = attr.Value
					}
				}
			case "v":
				inValue = true
			case "is":
				inInline = true
			case "t":
				if inInline {
					inInlineText++
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inValue = false
			case "t":
				if inInlineText > 0 {
					inInlineText--
				}
			case "is":
				inInline = false
			case "c":
				flushCell()
			case "row":
				flushRow()
			}
		case xml.CharData:
			if inValue && !inInline {
				_, _ = cellValue.Write(t)
			}
			if inInlineText > 0 {
				_, _ = inlineText.Write(t)
			}
		}
	}
	flushRow()
	return out.String(), nil
}

func extractWorkbookSheetNames(data []byte) map[string]string {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	names := map[string]string{}
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "sheet" {
			continue
		}
		var name, id string
		for _, attr := range start.Attr {
			switch attr.Name.Local {
			case "name":
				name = attr.Value
			case "id":
				if strings.HasSuffix(attr.Name.Space, "relationships") || attr.Name.Local == "id" {
					id = attr.Value
				}
			}
		}
		if name != "" && id != "" {
			names[id] = name
		}
	}
	return names
}

var sheetFilePattern = regexp.MustCompile(`^xl/(?:worksheets/sheet)(\d+)\.xml$`)

func extractXLSXText(data []byte) (string, error) {
	reader, err := newOOXMLReader(data)
	if err != nil {
		return "", err
	}
	sharedPart, ok, readErr := readZipFile(reader, "xl/sharedStrings.xml")
	if readErr != nil {
		return "", readErr
	}
	var shared []string
	if ok {
		shared, readErr = parseSharedStrings(sharedPart)
		if readErr != nil {
			return "", readErr
		}
	}
	// Sheet names are best-effort; the worksheet XML is authoritative for cells.
	sheetNames := map[string]string{}
	if workbook, ok, _ := readZipFile(reader, "xl/workbook.xml"); ok {
		sheetNames = extractWorkbookSheetNames(workbook)
	}
	type sheetEntry struct {
		index int
		name  string
	}
	sheets := make([]sheetEntry, 0)
	for _, file := range reader.File {
		match := sheetFilePattern.FindStringSubmatch(file.Name)
		if match == nil {
			continue
		}
		index, _ := strconv.Atoi(match[1])
		sheets = append(sheets, sheetEntry{index: index, name: file.Name})
	}
	sort.Slice(sheets, func(i, j int) bool { return sheets[i].index < sheets[j].index })
	if len(sheets) == 0 {
		return "", errors.New("XLSX document has no worksheets")
	}
	var out strings.Builder
	for _, sheet := range sheets {
		part, ok, readErr := readZipFile(reader, sheet.name)
		if readErr != nil {
			return "", readErr
		}
		if !ok {
			continue
		}
		text, parseErr := extractWorksheetText(part, shared)
		if parseErr != nil {
			return "", parseErr
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if out.Len() > 0 {
			_, _ = out.WriteString("\n\n")
		}
		title := fmt.Sprintf("Sheet %d", sheet.index)
		if name := sheetNames[fmt.Sprintf("rId%d", sheet.index)]; name != "" {
			title = name
		}
		fmt.Fprintf(&out, "[%s]\n%s", title, text)
	}
	return out.String(), nil
}

// ---- PDF text extraction (best-effort, pure Go, no font rasterization) ----

var pdfStreamMarker = []byte("stream")
var pdfEndStreamMarker = []byte("endstream")

func extractPDFText(data []byte) (string, error) {
	if !bytes.Contains(data[:minInt(len(data), 1024)], []byte("%PDF-")) {
		return "", errors.New("document is not a valid PDF")
	}
	streams := collectPDFStreams(data)
	if len(streams) == 0 {
		return "", errors.New("PDF document has no content streams")
	}
	unicodeMap := map[uint32]rune{}
	contentStreams := make([][]byte, 0, len(streams))
	for _, stream := range streams {
		if bytes.Contains(stream, []byte("beginbfchar")) || bytes.Contains(stream, []byte("beginbfrange")) {
			parsePDFToUnicode(stream, unicodeMap)
			continue
		}
		if !bytes.Contains(stream, []byte("BT")) && !bytes.Contains(stream, []byte("Tj")) && !bytes.Contains(stream, []byte("TJ")) {
			continue
		}
		contentStreams = append(contentStreams, stream)
	}
	var out strings.Builder
	for _, stream := range contentStreams {
		text := extractPDFContentStreamText(stream, unicodeMap)
		if strings.TrimSpace(text) == "" {
			continue
		}
		if out.Len() > 0 {
			_ = out.WriteByte('\n')
		}
		_, _ = out.WriteString(text)
	}
	result := out.String()
	if strings.TrimSpace(result) == "" {
		return "", errors.New("no extractable text found in PDF (the document may be scanned or use unsupported encodings)")
	}
	printable, total := 0, 0
	for _, r := range result {
		if unicode.IsSpace(r) {
			continue
		}
		total++
		if unicode.IsPrint(r) || r >= 0x4e00 && r <= 0x9fff {
			printable++
		}
	}
	if total == 0 || printable*2 < total {
		return "", errors.New("PDF text extraction produced unreadable content")
	}
	return result, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func collectPDFStreams(data []byte) [][]byte {
	streams := make([][]byte, 0)
	search := 0
	for {
		idx := bytes.Index(data[search:], pdfStreamMarker)
		if idx < 0 {
			break
		}
		pos := search + idx
		// Require the keyword to be delimited (not "endstream" or part of a name).
		if pos > 0 && isPDFNameByte(data[pos-1]) {
			search = pos + len(pdfStreamMarker)
			continue
		}
		afterKeyword := pos + len(pdfStreamMarker)
		if afterKeyword < len(data) && isPDFNameByte(data[afterKeyword]) {
			search = afterKeyword
			continue
		}
		dictStart := pos - 1
		for dictStart > 0 && pos-dictStart < 2048 {
			if data[dictStart] == '<' && dictStart > 0 && data[dictStart-1] == '<' {
				dictStart--
				break
			}
			dictStart--
		}
		dictEnd := pos
		dict := data[dictStart:dictEnd]
		start := afterKeyword
		if start < len(data) && data[start] == '\r' {
			start++
		}
		if start < len(data) && data[start] == '\n' {
			start++
		}
		endIdx := bytes.Index(data[start:], pdfEndStreamMarker)
		if endIdx < 0 {
			break
		}
		end := start + endIdx
		raw := data[start:end]
		raw = bytes.TrimRight(raw, "\r\n")
		search = end + len(pdfEndStreamMarker)
		if bytes.Contains(dict, []byte("/Subtype")) && bytes.Contains(dict, []byte("/Image")) {
			continue
		}
		decoded, ok := decodePDFStream(dict, raw)
		if !ok {
			continue
		}
		streams = append(streams, decoded)
	}
	return streams
}

func isPDFNameByte(b byte) bool {
	return b > 0x20 && b != '/' && b != '<' && b != '>' && b != '[' && b != ']' && b != '(' && b != ')'
}

func decodePDFStream(dict, raw []byte) ([]byte, bool) {
	if bytes.Contains(dict, []byte("/FlateDecode")) {
		if reader, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
			data, readErr := io.ReadAll(io.LimitReader(reader, maxInlineDocumentBytes+1))
			_ = reader.Close()
			if readErr == nil && len(data) <= maxInlineDocumentBytes {
				return data, true
			}
		}
		reader := flate.NewReader(bytes.NewReader(raw))
		data, readErr := io.ReadAll(io.LimitReader(reader, maxInlineDocumentBytes+1))
		_ = reader.Close()
		if readErr == nil && len(data) <= maxInlineDocumentBytes {
			return data, true
		}
		return nil, false
	}
	if bytes.Contains(dict, []byte("/Filter")) {
		return nil, false
	}
	if len(raw) > maxInlineDocumentBytes {
		return nil, false
	}
	return raw, true
}

func parseHexInt(s string) (uint32, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	value, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(value), true
}

func appendPDFCMapTarget(mapping map[uint32]rune, code uint32, target string) {
	target = strings.TrimSpace(target)
	if target == "" {
		return
	}
	target = strings.TrimPrefix(target, "<")
	target = strings.TrimSuffix(target, ">")
	raw := make([]byte, 0, len(target)/2)
	for i := 0; i+1 < len(target); i += 2 {
		value, err := strconv.ParseUint(target[i:i+2], 16, 8)
		if err != nil {
			return
		}
		raw = append(raw, byte(value))
	}
	if len(raw) == 0 {
		return
	}
	if len(raw) >= 2 && len(raw)%2 == 0 {
		units := make([]uint16, 0, len(raw)/2)
		for i := 0; i+1 < len(raw); i += 2 {
			units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
		}
		runes := utf16.Decode(units)
		if len(runes) > 0 {
			mapping[code] = runes[0]
		}
		return
	}
	mapping[code] = rune(raw[0])
}

func parsePDFToUnicode(stream []byte, mapping map[uint32]rune) {
	text := string(stream)
	if idx := strings.Index(text, "beginbfchar"); idx >= 0 {
		section := text[idx+len("beginbfchar"):]
		if end := strings.Index(section, "endbfchar"); end >= 0 {
			section = section[:end]
		}
		pairs := regexp.MustCompile(`<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f\s]*)>`).FindAllStringSubmatch(section, -1)
		for _, pair := range pairs {
			code, ok := parseHexInt(pair[1])
			if ok {
				appendPDFCMapTarget(mapping, code, pair[2])
			}
		}
	}
	if idx := strings.Index(text, "beginbfrange"); idx >= 0 {
		section := text[idx+len("beginbfrange"):]
		if end := strings.Index(section, "endbfrange"); end >= 0 {
			section = section[:end]
		}
		rangePattern := regexp.MustCompile(`<([0-9A-Fa-f]+)>\s*<([0-9A-Fa-f]+)>\s*(<[0-9A-Fa-f\s]*>|\[[^\]]*\])`)
		for _, match := range rangePattern.FindAllStringSubmatch(section, -1) {
			startCode, ok1 := parseHexInt(match[1])
			endCode, ok2 := parseHexInt(match[2])
			if !ok1 || !ok2 || endCode < startCode || endCode-startCode > 65535 {
				continue
			}
			targets := match[3]
			if strings.HasPrefix(targets, "[") {
				items := regexp.MustCompile(`<([0-9A-Fa-f\s]*)>`).FindAllStringSubmatch(targets, -1)
				for offset, item := range items {
					if startCode+uint32(offset) > endCode {
						break
					}
					appendPDFCMapTarget(mapping, startCode+uint32(offset), item[1])
				}
				continue
			}
			base, ok := parseHexInt(strings.Trim(strings.TrimSpace(targets), "<>"))
			if !ok {
				continue
			}
			for code := startCode; code <= endCode; code++ {
				_ = base
				appendPDFCMapTarget(mapping, code, fmt.Sprintf("<%04X>", base+code-startCode))
			}
		}
	}
}

func decodePDFLiteral(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' || i+1 >= len(raw) {
			out = append(out, c)
			continue
		}
		i++
		switch raw[i] {
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case '(', ')', '\\':
			out = append(out, raw[i])
		case '\r':
			if i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
		case '\n':
		default:
			if raw[i] >= '0' && raw[i] <= '7' {
				value := 0
				digits := 0
				for digits < 3 && i < len(raw) && raw[i] >= '0' && raw[i] <= '7' {
					value = value*8 + int(raw[i]-'0')
					i++
					digits++
				}
				i--
				out = append(out, byte(value))
			} else {
				out = append(out, raw[i])
			}
		}
	}
	return out
}

func decodePDFHexString(hexData string) []byte {
	cleaned := strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			return r
		}
		return -1
	}, hexData)
	if len(cleaned)%2 == 1 {
		cleaned += "0"
	}
	out := make([]byte, 0, len(cleaned)/2)
	for i := 0; i+1 < len(cleaned); i += 2 {
		value, err := strconv.ParseUint(cleaned[i:i+2], 16, 8)
		if err != nil {
			return nil
		}
		out = append(out, byte(value))
	}
	return out
}

func decodePDFTextBytes(raw []byte, unicodeMap map[uint32]rune) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		units := make([]uint16, 0, (len(raw)-2)/2)
		for i := 2; i+1 < len(raw); i += 2 {
			units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
		}
		return string(utf16.Decode(units))
	}
	if len(unicodeMap) > 0 {
		// Try 2-byte CID codes first when the mapping covers them.
		var builder strings.Builder
		hits, pairs := 0, 0
		for i := 0; i+1 < len(raw); i += 2 {
			code := uint32(raw[i])<<8 | uint32(raw[i+1])
			pairs++
			if r, ok := unicodeMap[code]; ok {
				_, _ = builder.WriteRune(r)
				hits++
			} else {
				_, _ = builder.WriteRune(unicode.ReplacementChar)
			}
		}
		if pairs > 0 && hits*2 >= pairs {
			return builder.String()
		}
		var single strings.Builder
		singleHits := 0
		for _, b := range raw {
			if r, ok := unicodeMap[uint32(b)]; ok {
				_, _ = single.WriteRune(r)
				singleHits++
			} else {
				_, _ = single.WriteRune(rune(b))
			}
		}
		if singleHits > 0 {
			return single.String()
		}
	}
	var out strings.Builder
	for _, b := range raw {
		if b == 0 {
			continue
		}
		if b < 0x20 && b != '\t' && b != '\n' && b != '\r' {
			continue
		}
		_, _ = out.WriteRune(rune(b))
	}
	return out.String()
}

func hexValue(b byte) int {
	switch {
	case b >= '0' && b <= '9':
		return int(b - '0')
	case b >= 'a' && b <= 'f':
		return int(b-'a') + 10
	case b >= 'A' && b <= 'F':
		return int(b-'A') + 10
	default:
		return -1
	}
}

func parsePDFLiteralAt(stream []byte, start int) ([]byte, int) {
	// start points at '('
	depth := 1
	raw := make([]byte, 0)
	i := start + 1
	for i < len(stream) {
		c := stream[i]
		if c == '\\' && i+1 < len(stream) {
			raw = append(raw, c, stream[i+1])
			i += 2
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return raw, i + 1
			}
		}
		raw = append(raw, c)
		i++
	}
	return raw, i
}

func parsePDFHexAt(stream []byte, start int) ([]byte, int) {
	// start points at '<' (not '<<')
	i := start + 1
	hexDigits := make([]byte, 0)
	for i < len(stream) && stream[i] != '>' {
		if hexValue(stream[i]) >= 0 {
			hexDigits = append(hexDigits, stream[i])
		}
		i++
	}
	if i < len(stream) {
		i++
	}
	return decodePDFHexString(string(hexDigits)), i
}

func extractPDFContentStreamText(stream []byte, unicodeMap map[uint32]rune) string {
	var out strings.Builder
	// Each frame tracks strings collected for a TJ array.
	type pendingString struct {
		raw []byte
	}
	var operands []pendingString
	var arrayStack [][]pendingString
	inTextObject := false
	newlinePending := false
	writeSeparator := func() {
		if out.Len() == 0 {
			return
		}
		if newlinePending {
			_ = out.WriteByte('\n')
			newlinePending = false
			return
		}
		last := out.String()[out.Len()-1]
		if last != ' ' && last != '\n' && last != '\t' {
			_ = out.WriteByte(' ')
		}
	}
	emit := func(raw []byte) {
		text := decodePDFTextBytes(raw, unicodeMap)
		if text == "" {
			return
		}
		writeSeparator()
		_, _ = out.WriteString(text)
	}
	i := 0
	for i < len(stream) {
		c := stream[i]
		switch {
		case c == '%':
			for i < len(stream) && stream[i] != '\n' && stream[i] != '\r' {
				i++
			}
		case c == '(':
			raw, next := parsePDFLiteralAt(stream, i)
			operands = append(operands, pendingString{raw: decodePDFLiteral(raw)})
			i = next
		case c == '<':
			if i+1 < len(stream) && stream[i+1] == '<' {
				// Skip a nested dictionary.
				depth := 0
				for i < len(stream) {
					if i+1 < len(stream) && stream[i] == '<' && stream[i+1] == '<' {
						depth++
						i += 2
						continue
					}
					if i+1 < len(stream) && stream[i] == '>' && stream[i+1] == '>' {
						depth--
						i += 2
						if depth <= 0 {
							break
						}
						continue
					}
					i++
				}
				continue
			}
			raw, next := parsePDFHexAt(stream, i)
			operands = append(operands, pendingString{raw: raw})
			i = next
		case c == '[':
			arrayStack = append(arrayStack, []pendingString{})
			i++
		case c == ']':
			if len(arrayStack) > 0 {
				frame := arrayStack[len(arrayStack)-1]
				arrayStack = arrayStack[:len(arrayStack)-1]
				if len(arrayStack) == 0 {
					operands = append(operands, frame...)
				} else {
					arrayStack[len(arrayStack)-1] = append(arrayStack[len(arrayStack)-1], frame...)
				}
			}
			i++
		case c == '/':
			i++
			for i < len(stream) && stream[i] > 0x20 && !strings.ContainsRune("[]<>()/", rune(stream[i])) {
				i++
			}
		case c == '\'' || c == '"':
			// String-show operators with quote syntax.
			if len(operands) > 0 {
				if c == '"' && len(operands) >= 2 {
					operands = operands[:len(operands)-2]
				} else {
					operands = operands[:len(operands)-1]
				}
			}
			newlinePending = true
			i++
		case isPDFDelimiter(c):
			i++
		default:
			start := i
			for i < len(stream) && !isPDFDelimiter(stream[i]) {
				i++
			}
			word := string(stream[start:i])
			switch word {
			case "BT":
				inTextObject = true
				operands = operands[:0]
			case "ET":
				if out.Len() > 0 {
					newlinePending = true
				}
				inTextObject = false
				operands = operands[:0]
			case "Tj":
				if inTextObject && len(operands) > 0 {
					emit(operands[len(operands)-1].raw)
				}
				operands = operands[:0]
			case "TJ":
				if inTextObject {
					for _, op := range operands {
						emit(op.raw)
					}
				}
				operands = operands[:0]
			case "'":
				if inTextObject && len(operands) > 0 {
					newlinePending = true
					emit(operands[len(operands)-1].raw)
				}
				operands = operands[:0]
			case "T*":
				if inTextObject {
					newlinePending = true
				}
				operands = operands[:0]
			case "Td", "TD", "Tm":
				if inTextObject {
					newlinePending = true
				}
				operands = operands[:0]
			default:
				// Numbers, booleans, names and unknown operators clear pending operands.
				if len(word) > 0 && (word[0] < '0' || word[0] > '9') && word[0] != '-' && word[0] != '+' && word[0] != '.' {
					operands = operands[:0]
				}
			}
		}
	}
	return strings.TrimSpace(out.String())
}

func isPDFDelimiter(b byte) bool {
	switch b {
	case 0, '\t', '\n', '\f', '\r', ' ':
		return true
	case '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}
