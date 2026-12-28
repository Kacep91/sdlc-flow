package flow

import (
	"errors"
	"fmt"
	"slices"

	"sdlc-flow/internal/markdown"
)

type docsPipeline struct {
	pages, navigation  []string
	waves              [][]string
	maxWaves, parallel int
}

func newDocsPipeline(c *config) *docsPipeline {
	paths := c.writePaths["code"]
	d := &docsPipeline{navigation: markdown.Navigation(paths), maxWaves: c.docWaves, parallel: c.docParallel}
	indexes := pathSet(d.navigation)
	for _, name := range paths {
		if !indexes[name] {
			d.pages = append(d.pages, name)
		}
	}
	return d
}

func (d *docsPipeline) scope() object {
	return object{"pages": d.pages, "navigation": d.navigation,
		"max_waves": d.maxWaves, "max_parallel_writers": d.parallel}
}

// Для короткого плана без waves распределяем отсортированные при выборе страницы
// поровну. Если страниц много, оставляем третью волну для зависимых разделов
func (d *docsPipeline) defaultWaves() [][]string {
	pages := d.pages
	count := min(2, len(pages))
	if d.maxWaves == 3 && len(pages) > 2*d.parallel {
		count = 3
	}
	var waves [][]string
	for ; count > 0; count-- {
		n := (len(pages) + count - 1) / count
		waves = append(waves, pages[:n:n])
		pages = pages[n:]
	}
	return waves
}

func (d *docsPipeline) schedule(plan object) error {
	if len(d.pages) == 0 || d.parallel < 1 {
		return errors.New("Для документации нужна хотя бы одна страница и один автор")
	}
	proposed, supplied := plan["waves"]
	if !supplied {
		d.waves = d.defaultWaves()
	} else {
		waves, ok := proposed.([]any)
		if !ok || len(waves) < min(2, len(d.pages)) || len(waves) > min(d.maxWaves, len(d.pages)) {
			return errors.New("Число волн не соответствует числу страниц или настройкам документации")
		}
		remaining := pathSet(d.pages)
		var schedule [][]string
		for _, group := range waves {
			paths, valid := stringList(group)
			if !valid || len(paths) == 0 {
				return errors.New("В каждой волне нужен непустой список путей к страницам")
			}
			for _, name := range paths {
				if !remaining[name] {
					return errors.New("В плане документации повторяется страница или указан путь вне задания волны")
				}
				delete(remaining, name)
			}
			schedule = append(schedule, paths)
		}
		if len(remaining) != 0 {
			return errors.New("В плане документации есть страницы без автора")
		}
		d.waves = schedule
	}
	plan["waves"], plan["navigation"] = d.waves, d.navigation
	return nil
}

// Внутри волны все авторы читают один снимок. В следующую волну попадут
// только полностью собранные страницы, в порядке плана, независимо от скорости ответов
func (w *workflow) writeDocumentation(pack object, d *docsPipeline) error {
	previous := make([]object, 0, len(d.pages))
	for i, pages := range d.waves {
		if err := w.writeDocsWave(pack, d, previous, i+1, pages); err != nil {
			return err
		}
		if i+1 == len(d.waves) && len(d.navigation) == 0 {
			return nil
		}
		for _, name := range pages {
			previous = append(previous, object{"path": name, "text": string(w.current[name].data)})
		}
		if err := w.storeProgress(); err != nil {
			return err
		}
	}
	return w.writeDocsWave(pack, d, previous, 0, d.navigation)
}

func (w *workflow) writeDocsWave(pack object, d *docsPipeline, previous []object, wave int, paths []string) error {
	phase, count := "write", len(paths)
	if wave == 0 {
		phase, count = "navigation", 1
	}
	jobs := make([]writerJob, count)
	for i := range jobs {
		targets := paths
		details := merge(d.scope(), object{"phase": phase, "writer": i + 1, "writers": count, "previous": previous})
		ref := object{"docs_phase": phase, "docs_waves": len(d.waves), "docs_writer": i + 1, "docs_writers": count}
		if wave != 0 {
			targets = paths[i : i+1 : i+1]
			details["wave"], ref["docs_wave"] = wave, wave
		}
		jobs[i] = writerJob{role: "code", pack: merge(pack, object{"documentation": details}), ref: ref, paths: targets}
	}

	drafts := sourceFiles{}
	for batch := range slices.Chunk(jobs, d.parallel) {
		if err := w.runWriters(batch, drafts); err != nil {
			return err
		}
	}
	if len(drafts) != len(paths) {
		return w.stopFor("docs_incomplete", "Авторы вернули не все страницы документации")
	}
	if wave > 0 && (wave < len(d.waves) || len(d.navigation) > 0) {
		if err := w.validateDocsDrafts(drafts, paths); err != nil {
			if w.ctx.Err() != nil {
				return w.ctx.Err()
			}
			return w.stopFor("docs_draft", fmt.Sprintf("Волна %d. %s", wave, err))
		}
		if err := w.autoTree.verifySource(); err != nil {
			if errors.Is(err, errSourceChanged) {
				return w.stopBeforePublish("source_changed", err.Error())
			}
			return err
		}
	}
	for name, draft := range drafts {
		if f, ok := w.current[name]; ok {
			draft.mode = f.mode
		}
		w.current[name] = draft
	}
	return nil
}
