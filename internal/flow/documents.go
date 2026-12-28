package flow

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sdlc-flow/internal/projectpath"
)

const wordMIME = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
const sheetMIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
const slidesMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

func archiveName(name string) bool {
	return len(name) <= 1024 && !strings.ContainsAny(name, ":\\") && validPath(name)
}

func (r *bundleDecoder) archive(data []byte, claimed string, depth int) (string, string, error) {
	if depth >= r.limits.depth {
		return "", "", bundleFailure{"limit", "archive depth limit"}
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", "", errors.New("invalid ZIP archive")
	}
	if len(archive.File) == 0 || len(archive.File) > r.entriesLeft {
		return "", "", bundleFailure{"limit", "archive entry limit"}
	}
	r.entriesLeft -= len(archive.File)
	members := map[string]*zip.File{}
	seen := map[string]string{}
	for _, file := range archive.File {
		dir := strings.HasSuffix(file.Name, "/")
		name := strings.TrimSuffix(file.Name, "/")
		mode := file.Mode()
		if !archiveName(name) || file.Flags&0x41 != 0 || (dir && (!mode.IsDir() || file.UncompressedSize64 != 0)) || (!dir && !mode.IsRegular()) || members[name] != nil {
			return "", "", bundleFailure{"format", "unsafe, duplicate or encrypted archive member"}
		}
		for part := name; part != "."; part = path.Dir(part) {
			key := projectpath.Fold(part)
			if existing, ok := seen[key]; ok && existing != part {
				return "", "", bundleFailure{"format", "archive path collision"}
			}
			seen[key] = part
		}
		members[name] = file
	}
	for name := range members {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if entry := members[parent]; entry != nil && !entry.Mode().IsDir() {
				return "", "", bundleFailure{"format", "archive file is a parent path"}
			}
		}
	}
	format := "application/zip"
	if members["[Content_Types].xml"] != nil || claimed == wordMIME || claimed == sheetMIME || claimed == slidesMIME {
		if members["[Content_Types].xml"] == nil || members["_rels/.rels"] == nil {
			return "", "", errors.New("invalid Office document")
		}
		for _, doc := range []struct{ part, mime string }{{"word/document.xml", wordMIME}, {"xl/workbook.xml", sheetMIME}, {"ppt/presentation.xml", slidesMIME}} {
			if part := members[doc.part]; part != nil && !part.Mode().IsDir() {
				if format != "application/zip" {
					return "", "", errors.New("ambiguous Office document")
				}
				format = doc.mime
			}
		}
		if format == "application/zip" {
			return "", "", bundleFailure{"format", "unsupported Office document"}
		}
	}
	if claimed != "application/octet-stream" && claimed != format && !(format == "application/zip" && claimed == "application/x-zip-compressed") {
		return "", "", bundleFailure{"format", "archive format does not match MIME"}
	}
	if format != "application/zip" {
		text, err := r.office(archive.File, format)
		return format, text, err
	}
	var text strings.Builder
	content := 0
	for _, file := range archive.File {
		if file.Mode().IsDir() {
			continue
		}
		content++
		data, err := r.zipMember(file)
		if err != nil {
			return "", "", err
		}
		_, extracted, err := r.material(data, "application/octet-stream", depth+1)
		if err != nil {
			return "", "", err
		}
		if extracted != "" {
			text.WriteString(extracted)
			text.WriteByte('\n')
		}
	}
	if content == 0 {
		return "", "", errors.New("empty archive")
	}
	return format, text.String(), nil
}

func (r *bundleDecoder) zipMember(file *zip.File) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if file.UncompressedSize64 > uint64(r.bytesLeft) {
		return nil, bundleFailure{"limit", "archive expansion limit"}
	}
	reader, err := file.Open()
	if errors.Is(err, zip.ErrAlgorithm) {
		return nil, bundleFailure{"format", "unsupported archive compression"}
	}
	if err != nil {
		return nil, errors.New("invalid archive member")
	}
	defer reader.Close()
	data, err := readLimited(reader, int(file.UncompressedSize64), "archive member")
	if err != nil || uint64(len(data)) != file.UncompressedSize64 {
		return nil, errors.New("invalid archive member bytes")
	}
	if err := r.consume(len(data)); err != nil {
		return nil, err
	}
	return data, nil
}

func (r *bundleDecoder) office(files []*zip.File, format string) (string, error) {
	var text strings.Builder
	var shared []string
	ordered := slices.Clone(files)
	slices.SortStableFunc(ordered, func(a, b *zip.File) int {
		if a.Name == "xl/sharedStrings.xml" && b.Name != a.Name {
			return -1
		}
		if b.Name == "xl/sharedStrings.xml" && a.Name != b.Name {
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	media := len(r.out.Images)
	for _, file := range ordered {
		if file.Mode().IsDir() {
			continue
		}
		name := file.Name
		lower := strings.ToLower(name)
		if strings.Contains(lower, "vbaproject") || strings.Contains(lower, "/embeddings/") || strings.Contains(lower, "/activex/") {
			return "", bundleFailure{"format", "Office macros or embedded objects are unsupported"}
		}
		data, err := r.zipMember(file)
		if err != nil {
			return "", err
		}
		switch kind := materialSignature(data); kind {
		case "image/png", "image/jpeg":
			if err := r.image(data, kind); err != nil {
				return "", err
			}
		default:
			if !strings.HasSuffix(name, ".xml") && !strings.HasSuffix(name, ".rels") {
				return "", bundleFailure{"format", "unsupported Office member"}
			}
			isShared := format == sheetMIME && name == "xl/sharedStrings.xml"
			worksheet := format == sheetMIME && strings.HasPrefix(name, "xl/worksheets/") && strings.HasSuffix(name, ".xml")
			visible := strings.HasPrefix(name, "word/") || strings.HasPrefix(name, "xl/") || strings.HasPrefix(name, "ppt/")
			emit := func(ref, value string) error {
				if isShared {
					shared = append(shared, value)
					return nil
				}
				length := len(value) + 1
				if ref != "" {
					length += len(ref) + 2
				}
				if err := r.consume(length); err != nil {
					return err
				}
				if ref != "" {
					text.WriteString(ref)
					text.WriteString(": ")
				}
				text.WriteString(value)
				text.WriteByte('\n')
				return nil
			}
			if err := officeXML(r.ctx, data, visible && !strings.HasSuffix(name, ".rels"), isShared, worksheet, shared, emit); err != nil {
				return "", err
			}
		}
	}
	if text.Len() == 0 && len(r.out.Images) == media {
		return "", errors.New("Office document has no supported content")
	}
	return text.String(), nil
}

func officeXML(ctx context.Context, data []byte, visible, sharedTable, worksheet bool, shared []string, emit func(ref, value string) error) error {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var tags []string
	var item, part strings.Builder
	var cellType, cellRef string
	roots := 0
	for count := 0; ; count++ {
		if count >= 1<<20 {
			return bundleFailure{"limit", "Office XML token limit"}
		}
		if count%512 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		token, err := decoder.Token()
		if err == io.EOF {
			if len(tags) != 0 || roots != 1 {
				return errors.New("invalid Office XML structure")
			}
			return nil
		}
		if err != nil {
			return errors.New("invalid Office XML")
		}
		switch tok := token.(type) {
		case xml.Directive:
			return bundleFailure{"format", "Office XML directives are unsupported"}
		case xml.ProcInst:
			if tok.Target != "xml" || roots != 0 {
				return bundleFailure{"format", "Office XML instructions are unsupported"}
			}
		case xml.StartElement:
			if len(tags) == 0 {
				roots++
			} else if visible && (tags[len(tags)-1] == "t" || tags[len(tags)-1] == "v") {
				return errors.New("invalid nested Office text")
			}
			if len(tags) >= 128 || roots != 1 {
				return bundleFailure{"limit", "Office XML depth or root limit"}
			}
			tags = append(tags, tok.Name.Local)
			switch tok.Name.Local {
			case "Relationship":
				var external bool
				var kind string
				for _, attr := range tok.Attr {
					if attr.Name.Local == "TargetMode" {
						external = strings.EqualFold(attr.Value, "External")
					}
					if attr.Name.Local == "Type" {
						kind = attr.Value
					}
				}
				if external && !strings.HasSuffix(kind, "/hyperlink") {
					return bundleFailure{"format", "Office external content is unsupported"}
				}
			case "c":
				if worksheet {
					item.Reset()
					cellType, cellRef = "", ""
					for _, attr := range tok.Attr {
						if attr.Name.Local == "t" {
							cellType = attr.Value
						}
						if attr.Name.Local == "r" && len(attr.Value) <= 16 && !strings.ContainsFunc(attr.Value, func(r rune) bool {
							return (r < 'A' || r > 'Z') && (r < '0' || r > '9')
						}) {
							cellRef = attr.Value
						}
					}
				}
			case "si":
				if sharedTable {
					item.Reset()
				}
			case "t", "v":
				part.Reset()
			}
		case xml.CharData:
			if len(tags) == 0 && len(bytes.TrimSpace(tok)) != 0 {
				return errors.New("invalid Office XML content")
			}
			if visible && len(tags) > 0 && (tags[len(tags)-1] == "t" || tags[len(tags)-1] == "v") {
				part.Write(tok)
			}
		case xml.EndElement:
			tags = tags[:len(tags)-1]
			if !visible {
				continue
			}
			switch tok.Name.Local {
			case "t", "v":
				value := part.String()
				if sharedTable || worksheet {
					item.WriteString(value)
				} else if hasText(value) {
					if err := emit("", value); err != nil {
						return err
					}
				}
			case "si":
				if sharedTable {
					if err := emit("", item.String()); err != nil {
						return err
					}
				}
			case "c":
				if !worksheet || item.Len() == 0 {
					continue
				}
				value := item.String()
				if cellType == "s" {
					idx, err := strconv.Atoi(strings.TrimSpace(value))
					if err != nil || idx < 0 || idx >= len(shared) {
						return errors.New("invalid Office shared string")
					}
					value = shared[idx]
				}
				if err := emit(cellRef, value); err != nil {
					return err
				}
			}
		}
	}
}

func pdfProbe() []byte {
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	content := "BT /F1 14 Tf 10 30 Td (SDLC PDF Probe) Tj ET\n"
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 1 /Kids [3 0 R] >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 120 60] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>", fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content),
	}
	offsets := []int{}
	for i, body := range objects {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return out.Bytes()
}

func pdfDecoderWarnings(stderr []byte) bool {
	for _, line := range strings.Split(string(stderr), "\n") {
		switch line {
		case "", "Fontconfig error: Cannot load default config file: No such file: (null)",
			"Fontconfig error: No writable cache directories", "\t/opt/homebrew/var/cache/fontconfig", "\t/var/empty/.cache/fontconfig":
		default:
			return false
		}
	}
	return true
}

func (r *bundleDecoder) pdf(data []byte) (string, error) {
	if r.pagesLeft <= 0 {
		return "", bundleFailure{"limit", "PDF page limit"}
	}
	tools := []string{"/opt/homebrew/bin/pdftotext", "/opt/homebrew/bin/pdftoppm"}
	for i, name := range tools {
		resolved, err := trustedExecutable(name, runtimeRoots)
		if err != nil {
			return "", bundleFailure{"decoder", "trusted PDF decoder unavailable"}
		}
		tools[i] = resolved
	}
	root, err := os.MkdirTemp(r.parent, ".sdlc-pdf-")
	if err != nil {
		return "", bundleFailure{"decoder", "private PDF workspace unavailable"}
	}
	defer os.RemoveAll(root)
	tree, scratch := filepath.Join(root, "input"), filepath.Join(root, "scratch")
	for _, path := range []string{tree, scratch} {
		if err := os.Mkdir(path, 0700); err != nil {
			return "", bundleFailure{"decoder", "private PDF workspace unavailable"}
		}
	}
	repo := r.repo
	if repo == "" {
		repo = filepath.Join(root, "blocked-repo")
	}
	agent, pi := filepath.Join(root, "blocked-agent"), filepath.Join(root, "blocked-pi")
	profile, err := checkProfile(repo, agent, pi, tree, scratch)
	if err != nil {
		return "", bundleFailure{"decoder", "PDF sandbox unavailable"}
	}
	decode := func(tool int, limit int, arguments ...string) ([]byte, error) {
		if limit <= 0 {
			return nil, bundleFailure{"limit", "PDF decoded data limit"}
		}
		argv := append([]string{tools[tool]}, arguments...)
		result, err := runCheck(r.ctx, tree, scratch, profile, argv, 12*time.Second, limit)
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			if err.Error() == "process output limit exceeded" || err.Error() == "process timed out" {
				return nil, bundleFailure{"limit", "PDF process limit"}
			}
			return nil, bundleFailure{"decoder", "PDF decoder failed under sandbox"}
		}
		if result.code != 0 || !pdfDecoderWarnings(result.stderr) {
			return nil, errors.New("PDF decoder refused document")
		}
		return result.stdout, nil
	}
	if !r.pdfProbed {
		if err := os.WriteFile(filepath.Join(tree, "probe.pdf"), pdfProbe(), 0600); err != nil {
			return "", bundleFailure{"decoder", "private PDF probe unavailable"}
		}
		text, err := decode(0, 1<<20, "-f", "1", "-l", "1", "-enc", "UTF-8", "probe.pdf", "-")
		if err != nil || !bytes.Contains(text, []byte("SDLC PDF Probe")) {
			return "", bundleFailure{"decoder", "trusted PDF text probe failed"}
		}
		page, err := decode(1, 1<<20, "-f", "1", "-l", "1", "-singlefile", "-scale-to", "256", "-png", "probe.pdf")
		if err != nil || materialSignature(page) != "image/png" {
			return "", bundleFailure{"decoder", "trusted PDF image probe failed"}
		}
		r.pdfProbed = true
	}
	if err := os.WriteFile(filepath.Join(tree, "material.pdf"), data, 0600); err != nil {
		return "", bundleFailure{"decoder", "private PDF input unavailable"}
	}
	text, err := decode(0, r.bytesLeft, "-f", "1", "-l", strconv.Itoa(r.pagesLeft+1), "-enc", "UTF-8", "material.pdf", "-")
	if err != nil {
		return "", err
	}
	pages := bytes.Count(text, []byte{'\f'})
	text = bytes.ReplaceAll(text, []byte{'\f'}, []byte{'\n'})
	if pages > r.pagesLeft {
		return "", bundleFailure{"limit", "PDF page limit"}
	}
	if pages < 1 || !textBytes(text) {
		return "", errors.New("invalid PDF data")
	}
	if err := r.consume(len(text)); err != nil {
		return "", err
	}
	for i := 1; i <= pages; i++ {
		page := strconv.Itoa(i)
		img, err := decode(1, r.bytesLeft, "-f", page, "-l", page, "-singlefile", "-scale-to", "1024", "-png", "material.pdf")
		if err != nil {
			return "", err
		}
		if err := r.image(img, "image/png"); err != nil {
			return "", err
		}
	}
	r.pagesLeft -= pages
	return string(text), nil
}
