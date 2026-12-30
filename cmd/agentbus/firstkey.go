package main

// The person's first API key, and control's turn keys (0.6.15, his call
// 2026-12-09).
//
// Every key has a policy; this one is the root key, with every level
// (policy.Root): control keeps only its hash, in the queue.
// The first one is made at setup, or on an upgrade is the token the data
// folder kept before, so nothing breaks. Its value is written once,
// to the token file (0600), as before: the file holds it only until the
// person has saved it where they keep secrets. Nothing of AgentBus reads the
// file to decide anything; up says, at each start the file is still there,
// that it may be moved out (SECURITY.md says how).
//
// The turn keys (turnKeysFile) sign turn tokens and seal stand-ins. An older
// control derived them from the main token. They are now random, made on
// the first start that has none, and derive from no key: a revoked key,
// the upgraded first one too, signs nothing (found in review, 2026-12-09).
// A turn that runs across the upgrade loses its token; up is restarted
// when idle.
//
// A key made before 0.6.15 has no prefix for redaction to know it by, and
// its value may be gone from the data folder. Every start pins every key's
// hash (pinKeyHashes), so the value is hidden wherever it appears.

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/staysup/agentbus/tokenshape"

	"github.com/staysup/agentbus/api"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/store"
)

// The data folder's files for keys.
const (
	// tokenFile holds the first key's value until the person moves it out.
	tokenFile = "token"
	// turnKeysFile holds control's two turn keys, in hex, one a line.
	turnKeysFile = "turn_keys"
)

// firstKeyName names the person's first key.
const firstKeyName = "first key"

// upgraded refuses a data folder of another release. This release changes no
// stored shape: it takes one of 0.7.6, and upgrades none.
func upgraded(home string) error {
	path := filepath.Join(home, "jobs.db")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	err := queue.CheckShape(path)
	switch {
	case errors.Is(err, queue.ErrTooOld):
		return fmt.Errorf("the data folder %s is from before agentbus 0.7.6: install 0.7.6 first and run its upgrade program, upgrade076, on the folder, then start this release", home)
	case errors.Is(err, queue.ErrOtherShape):
		return fmt.Errorf("the data folder %s is of a release this one does not know, such as a later one: start the release that wrote it", home)
	}
	return err
}

// firstKey makes the person's first API key when the queue has never had
// one: the token file's value on an upgrade from before 0.6.15, else a new
// key written to the token file. A queue that holds keys gets no new one. shown
// is the new key's value when this start made it, for up to show once; on an upgrade the person has it already. say is what the
// service log should tell the person while the token file exists, or "". A
// queue whose keys were all revoked gets no new one: agentbus open on this
// machine is the way back in.
func firstKey(home string, q *queue.Queue, st *store.Store, now time.Time) (shown, say string, err error) {
	file := filepath.Join(home, tokenFile)
	say = "your API key is saved in " + file + "; remove the file once you've saved it elsewhere"
	has, err := q.HasKeys(queue.DefaultTeam)
	if err != nil {
		return "", "", err
	}
	_, statErr := os.Stat(file)
	if has {
		if statErr == nil {
			return "", say, nil
		}
		return "", "", nil
	}
	upgrade := statErr == nil
	// The file first, then its hash: a stop between the two leaves the file,
	// which the next start takes as key one.
	tok, err := loadToken(file, tokenshape.PersonTokenPrefix)
	if err != nil {
		return "", "", err
	}
	redact.Known.Pin(tok)
	// The root key: every level (policy.Root).
	if _, err := q.CreateKey(queue.DefaultTeam, firstKeyName, policy.Root(), nil, api.HashOf(tok), now); err != nil {
		return "", "", err
	}
	// Its key.created.
	if _, err := jobs.RecordDue(q, st, nil); err != nil {
		return "", "", errors.New("the first key's record could not be stored")
	}
	if upgrade {
		return "", say, nil
	}
	return tok, say, nil
}

// pinKeyHashes pins the hash of every key control ever kept, revoked ones
// too, so redaction hides a key that has no prefix (one made before 0.6.15)
// wherever its value appears, with its value gone from the data folder.
func pinKeyHashes(q *queue.Queue) error {
	hashes, err := q.KeyHashes(queue.DefaultTeam)
	if err != nil {
		return errors.New("the keys could not be read")
	}
	for _, h := range hashes {
		redact.Known.PinHash(h)
	}
	return nil
}

// firstKeyOutput is what up prints, once, on the start that made the first
// key: on a terminal the key (firstKeyLines); else only the file that holds
// it, since the output may be a log.
func firstKeyOutput(key, file string, tty bool) string {
	if tty {
		return firstKeyLines(key, file)
	}
	return "\nYour first API key is in " + file + ". It is not printed here, since\n" +
		"this output is not a terminal. Move it where you keep secrets, then\n" +
		"remove the file. Lost every key? Run agentbus open on this machine.\n"
}

// firstKeyLines are what up prints on a terminal, once, on the start that
// made the first key: the key, and where the person keeps it.
func firstKeyLines(key, file string) string {
	return "\nYour first API key, shown this once:\n\n    " + key + "\n\n" +
		"Keep it where you keep secrets: a password manager, the Keychain, an\n" +
		"environment variable. It is also in " + file + " until you remove it.\n" +
		"Lost every key? Run agentbus open on this machine to sign in again.\n"
}

// loadTurnKeys reads turnKeysFile, or makes it with new random keys.
func loadTurnKeys(home string) (jobs.TurnKeys, error) {
	path := filepath.Join(home, turnKeysFile)
	b, err := os.ReadFile(path)
	if err == nil {
		return parseTurnKeys(path, b)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return jobs.TurnKeys{}, fmt.Errorf("the turn keys file %s could not be read", path)
	}
	// Never from a key: a key revoked must leave nothing it could sign.
	k, err := jobs.NewTurnKeys()
	if err != nil {
		return jobs.TurnKeys{}, errors.New("the turn keys could not be made")
	}
	text := hex.EncodeToString(k.Turn[:]) + "\n" + hex.EncodeToString(k.StandIn[:]) + "\n"
	if err := writeAtomic(path, []byte(text)); err != nil {
		return jobs.TurnKeys{}, fmt.Errorf("the turn keys file %s could not be written", path)
	}
	return k, nil
}

func parseTurnKeys(path string, b []byte) (jobs.TurnKeys, error) {
	var k jobs.TurnKeys
	lines := bytes.Fields(b)
	bad := fmt.Errorf("the turn keys file %s does not hold two keys; remove it (running turns then lose their tokens)", path)
	if len(lines) != 2 {
		return k, bad
	}
	for i, dst := range []*[32]byte{&k.Turn, &k.StandIn} {
		raw, err := hex.DecodeString(string(lines[i]))
		if err != nil || len(raw) != 32 {
			return k, bad
		}
		copy(dst[:], raw)
	}
	return k, nil
}

// writeAtomic writes path, 0600, by a rename, so a reader sees the old
// content or the new.
func writeAtomic(path string, b []byte) error {
	tmp := path + ".new"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		os.Remove(tmp)
	}
	return werr
}
