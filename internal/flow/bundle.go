package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const bundleJSONLimit = 12 << 20
const bundleInputLimit = 8 << 20
const bundleTextLimit = 64 << 10

type inputBundle struct {
	Text   string
	Files  []object
	Images [][]byte
}

type bundleFailure struct{ reason, message string }

func (e bundleFailure) Error() string { return e.message }

type attachmentFailure struct {
	index int
	err   error
}

func (e attachmentFailure) Error() string { return fmt.Sprintf("attachment %d: %v", e.index, e.err) }
func (e attachmentFailure) Unwrap() error { return e.err }

func bundleIssue(err error) object {
	var attachment attachmentFailure
	if !errors.As(err, &attachment) || attachment.index < 1 || attachment.index > 8 || errors.Is(err, context.Canceled) {
		return object{}
	}
	reason := "corrupt"
	var problem bundleFailure
	if errors.As(err, &problem) {
		reason = problem.reason
	} else if errors.Is(err, context.DeadlineExceeded) {
		reason = "limit"
	}
	return object{"attachment": attachment.index, "bundle_reason": reason}
}

type bundleLimits struct {
	decodedBytes, entries, depth, pages, pixels, timeoutMS int
}

func parseBundleLimits(value any, configured bool) (bundleLimits, error) {
	limits := bundleLimits{24 << 20, 512, 4, 12, 16 << 20, 25000}
	if !configured {
		return limits, nil
	}
	raw, err := optionalFields(value, "", "decoded_bytes entries depth pages pixels timeout_ms", "bundle limits")
	if err != nil {
		return limits, err
	}
	for _, field := range []struct {
		name   string
		target *int
	}{
		{"decoded_bytes", &limits.decodedBytes}, {"entries", &limits.entries}, {"depth", &limits.depth},
		{"pages", &limits.pages}, {"pixels", &limits.pixels}, {"timeout_ms", &limits.timeoutMS},
	} {
		if value, exists := raw[field.name]; exists {
			limit, ok := integer(value)
			if !ok || limit < 1 || limit > *field.target {
				return limits, errors.New("invalid bundle limit")
			}
			*field.target = limit
		}
	}
	return limits, nil
}

var bundleID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var bundleMIME = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]*/[a-z0-9][a-z0-9.+-]*$`)

func bundleName(name string) bool {
	return len(name) <= 255 && !strings.ContainsAny(name, "/\\:") && validPath(name)
}

func loadBundle(ctx context.Context, path string) (*inputBundle, error) {
	limits, _ := parseBundleLimits(nil, false)
	_, bundle, err := loadBundleFor(ctx, path, "", limits)
	return bundle, err
}

func loadBundleFor(ctx context.Context, path, repo string, limits bundleLimits) (string, *inputBundle, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(limits.timeoutMS)*time.Millisecond)
	defer cancel()
	name, raw, err := readPrivateInput(path, repo, bundleJSONLimit)
	if err != nil {
		return "", nil, errors.New("bundle cannot be read")
	}
	value, err := strictJSON(raw)
	if err != nil {
		return "", nil, errors.New("invalid bundle format")
	}
	manifest, err := fields(value, "version text files", "bundle")
	if err != nil {
		return "", nil, err
	}
	version, ok := integer(manifest["version"])
	text, textOK := manifest["text"].(string)
	files, fileOK := manifest["files"].([]any)
	if !ok || version != 1 || !textOK || len(text) > bundleTextLimit || !textBytes([]byte(text)) || !fileOK || len(files) > 8 {
		return "", nil, errors.New("invalid bundle envelope")
	}
	result := &inputBundle{Text: text, Files: []object{}}
	reader := bundleDecoder{ctx: ctx, parent: filepath.Dir(name), repo: repo, limits: limits, bytesLeft: limits.decodedBytes,
		entriesLeft: limits.entries, pixelsLeft: limits.pixels, pagesLeft: limits.pages, out: result}
	if err := reader.consume(len(text)); err != nil {
		return "", nil, err
	}
	seen := stringSet{}
	inputLeft := bundleInputLimit
	for i, value := range files {
		f, err := fields(value, "id name mime size data", "attachment")
		if err != nil {
			return "", nil, attachmentFailure{i + 1, errors.New("invalid fields")}
		}
		id, mime := str(f["id"]), str(f["mime"])
		size, ok := integer(f["size"])
		data, dataOK := f["data"].(string)
		if !bundleID.MatchString(id) || seen[id] || !ok || size < 0 || !dataOK {
			return "", nil, attachmentFailure{i + 1, errors.New("invalid metadata")}
		}
		if !bundleName(str(f["name"])) || !bundleMIME.MatchString(mime) || len(mime) > 127 {
			return "", nil, attachmentFailure{i + 1, bundleFailure{"format", "invalid name or MIME"}}
		}
		if size > inputLeft {
			return "", nil, attachmentFailure{i + 1, bundleFailure{"limit", "attachment input limit"}}
		}
		if len(data) != base64.StdEncoding.EncodedLen(size) || strings.ContainsAny(data, "\r\n") {
			return "", nil, attachmentFailure{i + 1, errors.New("invalid encoded bytes")}
		}
		seen[id] = true
		inputLeft -= size
		decoded, err := base64.StdEncoding.Strict().DecodeString(data)
		if err != nil || len(decoded) != size {
			return "", nil, attachmentFailure{i + 1, errors.New("invalid attachment size")}
		}
		start := len(result.Images)
		format, extracted, err := reader.material(decoded, mime, 0)
		if err != nil {
			return "", nil, attachmentFailure{i + 1, err}
		}
		entry := object{"id": id, "mime": mime, "size": size}
		if format != mime {
			entry["format"] = format
		}
		if extracted != "" {
			entry["text"] = extracted
		}
		if start < len(result.Images) {
			refs := make([]object, 0, len(result.Images)-start)
			for idx, data := range result.Images[start:] {
				refs = append(refs, object{"index": start + idx, "mime": materialSignature(data)})
			}
			entry["images"] = refs
		}
		result.Files = append(result.Files, entry)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	return name, result, nil
}

type bundleDecoder struct {
	ctx                                           context.Context
	parent, repo                                  string
	limits                                        bundleLimits
	bytesLeft, entriesLeft, pixelsLeft, pagesLeft int
	out                                           *inputBundle
	pdfProbed                                     bool
}

func (r *bundleDecoder) consume(size int) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if size < 0 || size > r.bytesLeft {
		return bundleFailure{"limit", "decoded data limit"}
	}
	r.bytesLeft -= size
	return nil
}

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

func materialSignature(data []byte) string {
	switch {
	case bytes.HasPrefix(data, pngSignature):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	case bytes.HasPrefix(data, []byte("PK\x03\x04")) || bytes.HasPrefix(data, []byte("PK\x05\x06")):
		return "application/zip"
	}
	return ""
}

func textBytes(data []byte) bool {
	return utf8.Valid(data) && !bytes.ContainsFunc(data, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n'
	})
}

func claimedText(mime string, data []byte) bool {
	switch mime {
	case "application/json", "application/ld+json":
		return json.Valid(data)
	case "application/javascript", "application/typescript", "application/x-javascript", "application/x-typescript", "application/xml",
		"application/yaml", "application/x-yaml", "application/sql", "application/toml", "application/graphql", "application/x-sh":
		return true
	}
	return strings.HasPrefix(mime, "text/") || mime == "application/octet-stream"
}

func (r *bundleDecoder) material(data []byte, claimed string, depth int) (string, string, error) {
	if err := r.ctx.Err(); err != nil {
		return "", "", err
	}
	format := materialSignature(data)
	if format == "application/zip" {
		return r.archive(data, claimed, depth)
	}
	if format != "" && claimed != "application/octet-stream" && claimed != format {
		return "", "", bundleFailure{"format", "attachment format does not match MIME"}
	}
	switch format {
	case "image/png", "image/jpeg":
		return format, "", r.image(data, format)
	case "application/pdf":
		text, err := r.pdf(data)
		return format, text, err
	default:
		if !textBytes(data) || !claimedText(claimed, data) {
			return "", "", bundleFailure{"format", "unsupported attachment format or MIME"}
		}
		if err := r.consume(len(data)); err != nil {
			return "", "", err
		}
		if claimed == "application/octet-stream" {
			claimed = "text/plain"
		}
		return claimed, string(data), nil
	}
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if len(data) > b.limit-b.Len() {
		return 0, bundleFailure{"limit", "normalized material limit"}
	}
	return b.Buffer.Write(data)
}

func (r *bundleDecoder) image(data []byte, mime string) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if len(r.out.Images) >= r.limits.entries {
		return bundleFailure{"limit", "image count limit"}
	}
	if materialSignature(data) != mime || !completeImage(data, mime) {
		return errors.New("unsupported or incomplete image")
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width < 1 || config.Height < 1 {
		return errors.New("invalid image dimensions")
	}
	if config.Width > 4096 || config.Height > 4096 || config.Width*config.Height > r.pixelsLeft {
		return bundleFailure{"limit", "image pixel limit"}
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || img.Bounds().Dx() != config.Width || img.Bounds().Dy() != config.Height {
		return errors.New("invalid image data")
	}
	buffer := boundedBuffer{limit: r.bytesLeft}
	if mime == "image/jpeg" {
		err = jpeg.Encode(&buffer, img, &jpeg.Options{Quality: 90})
	} else {
		err = png.Encode(&buffer, img)
	}
	if err != nil {
		var limit bundleFailure
		if errors.As(err, &limit) {
			return limit
		}
		return errors.New("image normalization failed")
	}
	if err := r.consume(buffer.Len()); err != nil {
		return err
	}
	r.pixelsLeft -= config.Width * config.Height
	r.out.Images = append(r.out.Images, buffer.Bytes())
	return nil
}

func completeImage(data []byte, mime string) bool {
	if mime == "image/png" {
		for data = data[len(pngSignature):]; len(data) >= 12; {
			length := int(binary.BigEndian.Uint32(data[:4]))
			if length > len(data)-12 {
				return false
			}
			switch string(data[4:8]) {
			case "IEND":
				return length == 0 && len(data) == 12
			case "acTL", "fcTL", "fdAT":
				return false
			}
			data = data[12+length:]
		}
		return false
	}
	return completeJPEG(data)
}

func completeJPEG(data []byte) bool {
	for i := 2; i < len(data) && data[i] == 0xff; {
		for i < len(data) && data[i] == 0xff {
			i++
		}
		if i == len(data) {
			break
		}
		marker := data[i]
		i++
		switch marker {
		case 0xd9:
			return i == len(data)
		case 0x01:
			continue
		}
		if len(data)-i < 2 {
			break
		}
		length := int(binary.BigEndian.Uint16(data[i:]))
		if length < 2 || length > len(data)-i {
			break
		}
		i += length
		if marker != 0xda {
			continue
		}
	scan:
		for i+1 < len(data) {
			if data[i] != 0xff {
				i++
				continue
			}
			next := data[i+1]
			switch {
			case next == 0xff:
				i++
			case next == 0 || (next >= 0xd0 && next <= 0xd7):
				i += 2
			default:
				break scan
			}
		}
	}
	return false
}
