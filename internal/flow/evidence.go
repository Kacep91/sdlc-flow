package flow

import (
	"bytes"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const screenshotLimit = 1 << 20
const screenshotsLimit = 3 << 20
const screenshotCount = 4

var screenshotBasename = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}\.(png|jpe?g)$`)

func readScreenshot(dir *os.File, name string) ([]byte, string, error) {
	file, err := (&runDirectory{dir: dir}).file(name, os.O_RDONLY)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	data, err := readLimited(file, screenshotLimit, "screenshot")
	if err != nil {
		return nil, "", err
	}
	mime := imageMime(data)
	if (strings.HasSuffix(name, ".png") && mime != "image/png") || (!strings.HasSuffix(name, ".png") && mime != "image/jpeg") {
		return nil, "", errors.New("invalid screenshot format")
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 16<<20 {
		return nil, "", errors.New("invalid screenshot dimensions")
	}
	if _, _, err = image.Decode(bytes.NewReader(data)); err != nil {
		return nil, "", errors.New("invalid screenshot data")
	}
	return data, mime, nil
}

func (w *workflow) collectScreenshots(scratch, relative string, screenshots []object) ([]object, error) {
	if len(screenshots) == screenshotCount {
		return screenshots, nil
	}
	dir, err := openDirectory(scratch)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := os.ReadDir(scratch)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, shot := range screenshots {
		total += shot["size"].(int)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !screenshotBasename.MatchString(name) || !entry.Type().IsRegular() {
			continue
		}
		data, mime, err := readScreenshot(dir, name)
		if err != nil || total+len(data) > screenshotsLimit {
			continue
		}
		screenshots = append(screenshots, object{"path": filepath.Join(relative, name), "size": len(data), "mime": mime})
		total += len(data)
		if len(screenshots) == screenshotCount {
			break
		}
	}
	return screenshots, nil
}

func (w *workflow) verifyScreenshots(screenshots []object) error {
	for _, item := range screenshots {
		path := str(item["path"])
		dir, err := openDirectory(filepath.Join(w.out, filepath.Dir(path)))
		if err != nil {
			return errors.New("screenshot changed after checks")
		}
		data, mime, err := readScreenshot(dir, filepath.Base(path))
		dir.Close()
		if err != nil || len(data) != item["size"] || mime != str(item["mime"]) {
			return errors.New("screenshot changed after checks")
		}
	}
	return nil
}
