package flow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const storedMaterialsLimit = 48 << 20

type roleMaterials struct {
	packs  []object
	images [][]byte
}

func (m *roleMaterials) add(b *inputBundle) {
	if b == nil {
		return
	}
	m.packs = append(m.packs, object{"text": b.Text, "files": b.Files,
		"image_offset": len(m.images), "image_count": len(b.Images)})
	m.images = append(m.images, b.Images...)
}

// Текст уже есть в записи уточнения, поэтому прикладываем только файлы и изображения
func (m *roleMaterials) amendment(a *analyzedAmendment) object {
	b := a.bundle
	if b == nil || len(b.Files)+len(b.Images) == 0 {
		return a.record
	}
	index := len(m.packs)
	m.add(b)
	delete(m.packs[index], "text")
	return merge(a.record, object{"material_index": index})
}

func storedBundle(b *inputBundle) object {
	images := make([]string, len(b.Images))
	for i, image := range b.Images {
		images[i] = base64.StdEncoding.EncodeToString(image)
	}
	return object{"text": b.Text, "files": b.Files, "images": images}
}

func restoreBundle(v any) (*inputBundle, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := fields(v, "text files images", "stored materials")
	if err != nil {
		return nil, err
	}
	b := &inputBundle{Text: str(raw["text"]), Files: []object{}}
	files, fileOK := raw["files"].([]any)
	images, imageOK := stringList(raw["images"])
	if !fileOK || !imageOK {
		return nil, errors.New("invalid stored materials")
	}
	for _, v := range files {
		file, ok := v.(object)
		if !ok {
			return nil, errors.New("invalid stored material metadata")
		}
		b.Files = append(b.Files, file)
	}
	for _, encoded := range images {
		data, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || imageMime(data) == "" {
			return nil, errors.New("invalid stored image")
		}
		b.Images = append(b.Images, data)
	}
	return b, nil
}

func imageMime(data []byte) string {
	switch mime := http.DetectContentType(data); mime {
	case "image/png", "image/jpeg":
		return mime
	}
	return ""
}

type imageProof struct {
	mime string
	data []byte
}

func imageExpectations(images [][]byte) ([]imageProof, int, error) {
	proof := make([]imageProof, len(images))
	size := 0
	for i, data := range images {
		mime := imageMime(data)
		if mime == "" {
			return nil, 0, errors.New("invalid normalized image type")
		}
		proof[i] = imageProof{mime, data}
		size += len(data)
	}
	return proof, size, nil
}

func deliveredImages(message object, expected []imageProof) bool {
	blocks, ok := message["content"].([]any)
	if !ok {
		return false
	}
	i := 0
	for _, item := range blocks {
		block, ok := item.(object)
		if !ok {
			return false
		}
		if str(block["type"]) != "image" {
			continue
		}
		if i >= len(expected) || str(block["mimeType"]) != expected[i].mime {
			return false
		}
		data, err := base64.StdEncoding.Strict().DecodeString(str(block["data"]))
		if err != nil || !bytes.Equal(data, expected[i].data) {
			return false
		}
		i++
	}
	return i == len(expected)
}

func stageImages(images [][]byte, proofs []imageProof) (argv []string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("/private/tmp", "flow-")
	if err != nil {
		return nil, nil, errors.New("cannot stage private images")
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	for i, data := range images {
		ext := ".jpg"
		if proofs[i].mime == "image/png" {
			ext = ".png"
		}
		file := filepath.Join(dir, fmt.Sprintf("%04d%s", i+1, ext))
		if err := os.WriteFile(file, data, 0600); err != nil {
			cleanup()
			return nil, nil, errors.New("cannot stage private image")
		}
		argv = append(argv, "@"+file)
	}
	return argv, cleanup, nil
}

func (w *workflow) prepareImageReader() error {
	if err := w.checkImageSettings(); err != nil {
		return err
	}
	if w.imageModels == nil {
		argv := append(slices.Clone(piCatalogFlags), "--list-models")
		result, err := w.runPiTransport(w.ctx, argv, piCatalogTraffic, "", min(w.config.timeout, 20*time.Second), 2<<20, nil)
		if err != nil || result.code != 0 {
			return errors.New("image capabilities could not be verified")
		}
		lines := strings.Split(strings.TrimSpace(string(result.stdout)), "\n")
		if !slices.Equal(strings.Fields(lines[0]), []string{"provider", "model", "context", "max-out", "thinking", "images"}) {
			return errors.New("image capabilities could not be verified")
		}
		models := map[string]bool{}
		for _, line := range lines[1:] {
			columns := strings.Fields(line)
			if len(columns) != 6 {
				return errors.New("invalid image capability catalog")
			}
			key := columns[0] + ":" + columns[1]
			if _, exists := models[key]; exists {
				return errors.New("ambiguous image capability catalog")
			}
			if !slices.Contains([]string{"yes", "no"}, columns[5]) {
				return errors.New("invalid image capability catalog")
			}
			models[key] = columns[5] == "yes"
		}
		w.imageModels = models
	}
	if w.config.subscriptionRoutes {
		for _, candidate := range w.config.routesFor("explore") {
			if w.supportsImages(candidate) {
				return nil
			}
		}
	} else if w.supportsImages(routeOf(w.config.roles["explore"])) {
		return nil
	}
	return errors.New("no configured explorer can read images")
}

func (w *workflow) supportsImages(route modelRoute) bool {
	return w.imageModels[route.provider+":"+route.model]
}

func (w *workflow) checkImageSettings() error {
	agent, err := w.agentDirectory()
	if err != nil {
		return errors.New("cannot verify Pi image settings")
	}
	data, err := readBytes(filepath.Join(agent, "settings.json"), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var settings struct {
		Images struct {
			BlockImages bool `json:"blockImages"`
		} `json:"images"`
	}
	if err != nil || json.Unmarshal(data, &settings) != nil {
		return errors.New("cannot verify Pi image settings")
	}
	if settings.Images.BlockImages {
		return errors.New("images are disabled in Pi settings")
	}
	return nil
}

var piCatalogFlags = []string{"pi", "--offline", "--no-extensions", "--no-mcp", "--no-session", "--no-context-files", "--no-skills", "--no-prompt-templates", "--no-themes"}

func (w *workflow) runMaterialRole(ctx context.Context, inv invocation) (processResult, error) {
	provider := str(inv.selection["provider"])
	if len(inv.images) == 0 {
		return w.runPiTransport(ctx, inv.argv, piModelTraffic, provider, w.config.timeout, w.config.outputLimit, inv.payload)
	}
	args, cleanup, err := stageImages(inv.images, inv.imageProof)
	if err != nil {
		return processResult{}, err
	}
	defer cleanup()
	// Pi повторяет изображения пользователя в нескольких событиях JSONL.
	// Учитываем эти копии отдельно, чтобы они не расходовали лимит ответа роли
	limit := w.config.outputLimit
	for _, image := range inv.images {
		overhead := 4 * base64.StdEncoding.EncodedLen(len(image))
		limit += min(overhead, int(^uint(0)>>1)-limit)
	}
	return w.runPiTransport(ctx, slices.Concat(inv.argv, args), piModelTraffic, provider, w.config.timeout, limit, inv.payload)
}
