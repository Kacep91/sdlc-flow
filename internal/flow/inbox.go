package flow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
)

const (
	inboxName         = ".amend-inbox.json"
	inboxLock         = ".amend-inbox.lock"
	inboxIndexLimit   = 256 << 10
	inboxStorageLimit = 64 << 20
	inboxDecodeTime   = 90 * time.Second
)

type amendmentEntry struct {
	id, state                string
	revision, deadline, size int
}

func (a amendmentEntry) queuedRow() object {
	return journalRow("amendment", "accepted", object{"status": "queued", "amendment_id": a.id,
		"revision": a.revision, "attempt_id": "amendment:" + a.id})
}

func (a amendmentEntry) identity() object { return object{"id": a.id} }
func (a amendmentEntry) file() string     { return ".amend-bundle-" + a.id + ".json" }

func (d *runDirectory) inbox() ([]amendmentEntry, error) {
	raw, err := d.read(inboxName, inboxIndexLimit)
	if raw == nil || err != nil {
		return nil, err
	}
	if _, err = fields(raw, "entries", "inbox"); err != nil {
		return nil, err
	}
	values, ok := raw["entries"].([]any)
	if !ok {
		return nil, errors.New("invalid amendment inbox")
	}
	entries := make([]amendmentEntry, 0, len(values))
	seen := stringSet{}
	for _, v := range values {
		item, err := fields(v, "id status revision deadline_ms size", "inbox entry")
		if err != nil {
			return nil, err
		}
		a := amendmentEntry{id: str(item["id"]), state: str(item["status"])}
		a.revision, _ = integer(item["revision"])
		a.deadline, _ = integer(item["deadline_ms"])
		a.size, _ = integer(item["size"])
		if !amendmentID.MatchString(a.id) || seen[a.id] || a.revision < 1 || a.deadline <= 0 ||
			!slices.Contains([]string{"pending", "queued", "rejected"}, a.state) || (a.state == "queued" && (a.size < 1 || a.size > storedMaterialsLimit)) {
			return nil, errors.New("invalid amendment inbox entry")
		}
		entries = append(entries, a)
		seen[a.id] = true
	}
	return entries, nil
}

func (d *runDirectory) saveInbox(entries []amendmentEntry) error {
	values := make([]object, 0, len(entries))
	for _, a := range entries {
		values = append(values, object{"id": a.id, "status": a.state,
			"revision": a.revision, "deadline_ms": a.deadline, "size": a.size})
	}
	state := object{"entries": values}
	if len(jsonLine(state)) > inboxIndexLimit {
		return errors.New("amendment inbox resource limit")
	}
	return d.replace(inboxName, state)
}

func (d *runDirectory) amendmentEntries() ([]amendmentEntry, error) {
	entries, err := d.inbox()
	if err != nil {
		return nil, err
	}
	expected := make([][]byte, 0, len(entries))
	for _, a := range entries {
		if a.state == "queued" {
			expected = append(expected, jsonBytes(a.queuedRow()))
		}
	}
	matched := 0
	mismatch, err := d.hasJournalRow(func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"stage":"amendment"`)) || !bytes.Contains(line, []byte(`"event":"accepted"`)) {
			return false
		}
		if matched == len(expected) || !bytes.Equal(line, expected[matched]) {
			return true
		}
		matched++
		return false
	})
	if err != nil || mismatch || matched != len(expected) {
		return nil, errors.New("amendment inbox does not match the journal")
	}
	return entries, nil
}

func (d *runDirectory) verifyAmendment(a amendmentEntry) error {
	expected := jsonBytes(a.queuedRow())
	found, err := d.hasJournalRow(func(line []byte) bool { return bytes.Equal(line, expected) })
	if err != nil || !found {
		return errors.New("amendment receipt is incomplete")
	}
	return nil
}

func (d *runDirectory) amendmentPayload(a amendmentEntry) (object, *inputBundle, error) {
	if err := d.verifyAmendment(a); err != nil {
		return nil, nil, err
	}
	data, err := d.read(a.file(), a.size)
	if err != nil || data == nil {
		return nil, nil, errors.New("amendment material integrity check failed")
	}
	b, err := restoreBundle(data)
	if err != nil || b == nil {
		return nil, nil, errors.New("amendment material binding changed")
	}
	return merge(a.identity(), object{"text": b.Text}), b, nil
}

func receiptCLI(ctx context.Context, args cliArgs) int {
	id := args.values["id"]
	if !amendmentID.MatchString(id) {
		return 3
	}
	out, err := absolute(args.values["out"])
	if err != nil {
		return 3
	}
	fd, err := openPrivate(out)
	if err != nil {
		return 3
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	confirmed := false
	err = d.withGate(func(gate *os.File) error { return waitAmendGate(ctx, gate) }, func() error {
		entries, err := d.amendmentEntries()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.id == id && entry.state == "queued" {
				if _, _, err := d.amendmentPayload(entry); err != nil {
					return err
				}
				confirmed = true
				break
			}
		}
		return nil
	})
	if err != nil || !confirmed || ctx.Err() != nil {
		return 3
	}
	return writeAmendReceipt(object{"id": id, "status": "queued"})
}

func bundleAmendCLI(ctx context.Context, args cliArgs) int {
	result := object{"status": "unknown"}
	id := args.values["id"]
	if !amendmentID.MatchString(id) {
		return writeAmendReceipt(merge(result, object{"status": "invalid"}))
	}
	out, err := absolute(args.values["out"])
	if err != nil {
		return writeAmendReceipt(result)
	}
	fd, err := openPrivate(out)
	if err != nil {
		return writeAmendReceipt(result)
	}
	defer fd.Close()
	d := runDirectory{dir: fd}
	binding, err := d.activeBinding()
	if err != nil {
		return writeAmendReceipt(result)
	}
	repo := str(binding["repo"])
	name := args.values["bundle"]
	inputLimit, _ := integer(binding["input_limit"])
	limits, err := parseBundleLimits(binding["bundle_limits"], binding["bundle_limits"] != nil)
	if err != nil || inputLimit < 1 {
		return writeAmendReceipt(result)
	}
	limits.decodedBytes = min(limits.decodedBytes, inputLimit)
	// Резервируем ID заранее, чтобы успеть отклонить нечитаемый пакет до публикации
	result["id"] = id
	var issue object
	status, err := d.submitAmendment(ctx, id, func(decodeCtx context.Context) (*inputBundle, error) {

		_, bundle, err := loadBundleFor(decodeCtx, name, repo, limits)
		if err != nil {
			issue = bundleIssue(err)
			return nil, err
		}
		if bundle == nil {
			return nil, errors.New("invalid amendment package")
		}
		if !bundleFits(bundle, inputLimit) {
			return nil, errors.New("amendment material limit exceeded")
		}
		return bundle, nil
	})
	if err == nil {
		result["status"] = status
		if status == "invalid" {
			result = merge(result, issue)
		}
	}
	return writeAmendReceipt(result)
}

func bundleFits(bundle *inputBundle, limit int) bool {
	if bundle == nil || limit <= 0 {
		return false
	}
	size := len(bundle.Text) + len(jsonBytes(bundle.Files))
	for _, image := range bundle.Images {
		size += len(image)
	}
	return size <= limit
}

func (d *runDirectory) submitAmendment(ctx context.Context, id string, decode func(context.Context) (*inputBundle, error)) (string, error) {
	serial, err := d.file(inboxLock, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return "unknown", err
	}
	defer serial.Close()
	if err := waitAmendGate(ctx, serial); err != nil {
		return "unknown", err
	}
	state, reserved := "unknown", false
	gate := func(transaction func() error) error {
		return d.withGate(func(fd *os.File) error { return waitAmendGate(ctx, fd) }, transaction)
	}
	err = gate(func() error {
		phase, revision, err := d.currentPhase()
		if err != nil || phase == "" {
			return err
		}
		entries, err := d.inbox()
		if err != nil {
			return err
		}
		for _, a := range entries {
			if a.id != id {
				continue
			}
			switch {
			case a.state == "queued":
				if err := d.verifyAmendment(a); err != nil {
					return err
				}
				state = "duplicate"
			case a.state == "rejected":
				state = "invalid"
			}
			return nil
		}
		if phase == "closed" {
			state = "closed"
			return nil
		}
		live, err := d.live()
		if err != nil || !live {
			return err
		}
		for _, a := range entries {
			if a.state == "rejected" {
				state = "closed"
				return nil
			}
			if a.state == "pending" {
				return nil
			}
		}
		entries = append(entries, amendmentEntry{id: id, state: "pending", revision: revision,
			deadline: int(time.Now().Add(inboxDecodeTime).UnixMilli())})
		if err := d.saveInbox(entries); err != nil {
			return err
		}
		reserved = true
		return nil
	})
	if err != nil || !reserved {
		return state, err
	}
	decodeCtx, cancel := context.WithTimeout(ctx, inboxDecodeTime)
	bundle, decodeErr := decode(decodeCtx)
	if decodeErr == nil {
		decodeErr = decodeCtx.Err()
	}
	cancel()
	err = gate(func() error {
		phase, revision, err := d.currentPhase()
		if err != nil || phase != "open" {
			state = "closed"
			return err
		}
		if live, err := d.live(); err != nil || !live {
			return err
		}
		entries, err := d.inbox()
		if err != nil || len(entries) == 0 {
			return errors.New("amendment reservation disappeared")
		}
		a := &entries[len(entries)-1]
		if a.id != id || a.state != "pending" {
			return errors.New("amendment reservation changed")
		}
		var payload []byte
		var stored object
		if decodeErr == nil && bundle != nil {
			stored = storedBundle(bundle)
			payload = jsonLine(stored)
		}
		used := 0
		for _, item := range entries {
			used += item.size
		}
		if len(payload) == 0 || len(payload) > storedMaterialsLimit || len(payload) > inboxStorageLimit-used {
			a.state = "rejected"
			if err := d.saveInbox(entries); err != nil {
				return err
			}
			state = "invalid"
			return nil
		}
		a.state, a.revision, a.size = "queued", revision, len(payload)
		if err := d.writeNew(a.file(), 0600, payload); err != nil {
			return err
		}
		if err := d.durableRow(a.queuedRow(), func() error { return d.saveInbox(entries) }); err != nil {
			return err
		}
		state = "queued"
		return nil
	})
	if err != nil || ctx.Err() != nil {
		return "unknown", errors.Join(err, ctx.Err())
	}
	return state, nil
}

func rejectedAmendment(a amendmentEntry) error {
	return fmt.Errorf("amendment %s was refused or did not finish", a.id)
}
