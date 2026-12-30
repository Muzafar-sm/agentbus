package main

// The open socket (0.6.15, his call 2026-12-09): how agentbus open gets a
// one-time sign-in link once control keeps API keys as hashes only.
//
// How others keep a local control socket to its owner, read first
// (DESIGN_PRINCIPLES #17):
//   - Docker: /var/run/docker.sock, root:docker, mode 0660. The file's owner
//     and mode are the whole check; any member of the group is root.
//   - Tailscale: tailscaled.sock, 0600 when it cannot see the peer, else
//     0666 with every connection's peer read from the kernel (SO_PEERCRED on
//     Linux, LOCAL_PEERCRED on macOS, github.com/tailscale/peercred) and
//     checked against who may act.
//
//   - Tailscale on macOS, where its app's LocalAPI cannot be kept to one
//     user by the socket alone, also asks for a token from a file only that
//     user can read (safesocket's sameuserproof).
//
// The rule followed here: all three. The socket is in the 0700 data folder,
// made 0600 by the person's OS user; every connection's peer uid, read from
// the kernel, must be the service's own uid, or the connection is closed
// unread; and POST /code must carry the proof, a random value up writes at
// each start to openProofFile (0600) in the data folder. It takes no key.
// It offers one action: POST /code, a new one-time sign-in code and the
// link with it. Everything else on it is refused.
//
// Why the proof (found 2026-12-09, a real srt 0.0.83 wall on macOS): a turn in
// the box runs as the person's user, so the uid check lets it in,
// and its wall cannot shut one Unix path. With no network filter srt's
// macOS profile is (allow network*), which takes in connect() to every Unix
// socket path; hiding the data folder (deny file-read*) does not cover a
// connect. srt has no setting for a denied socket path. What the wall does
// keep is reads: the data folder is hidden whole from turns in the box
// on every platform (the same rule that keeps turn_keys and settings.db from
// them), so a turn can connect but cannot read the proof, and gets no code.
//
// A Direct agent runs as the person's user, outside any wall, and could
// read the proof too: Direct is the person (a guard, not a boundary).
//
// Windows has no such socket yet (opensock_other.go): up says so, and the
// link up prints at its start is the way in there.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/staysup/agentbus/tokenshape"
)

// openSocketFile is the socket's name in the data folder. Short, since a
// Unix socket's whole path must fit in 103 bytes on macOS.
const openSocketFile = "ab.sock"

// maxSocketPath is the longest Unix socket path every supported OS takes
// (macOS: 104 bytes with the closing NUL).
const maxSocketPath = 103

// openCodePath is the socket's one route.
const openCodePath = "/code"

// openProofFile holds the socket's proof (0600), made new at each start and
// removed by a clean stop. agentbus open reads it and sends it.
const openProofFile = "open_proof"

// OpenRequest is POST /code's body.
type OpenRequest struct {
	Proof string `json:"proof"`
}

// Fixed wording.
const (
	openSocketOnly     = "this socket makes a sign-in code only: POST /code"
	openSocketNoProof  = "POST /code needs the proof from the data folder's " + openProofFile + ", as agentbus open sends it"
	openSocketTooLong  = "agentbus open has no socket: the data folder's path is too long for one; use the link up printed at its start"
	openSocketInUse    = "agentbus open has no socket: another service answers on this data folder's"
	openSocketNotMade  = "agentbus open has no socket: it could not be made in the data folder"
	openSocketNoOSHere = "agentbus open has no socket on this system yet; use the link up printed at its start"
)

// OpenCode is the socket's reply to POST /code.
type OpenCode struct {
	// Link is the cockpit's sign-in link with the code: it works once, for
	// api.SignInTTL.
	Link string `json:"link"`
	// NoCockpit says the service's build holds no cockpit: the link's
	// page says so, and the code is for the sign-in API instead.
	NoCockpit bool `json:"no_cockpit,omitempty"`
}

// peerUID reads the uid of the process at the other end of c from the
// kernel. A test hands its own.
type peerUID func(c net.Conn) (int, error)

// openSocket is the running socket.
type openSocket struct {
	path string
	info os.FileInfo // the socket as made, so a stop removes only its own
	// proofPath holds proof, this start's: a stop removes the file only
	// while it still holds this value. Never by the file's identity: a
	// filesystem that reuses a freed inode at once (ext4, tmpfs) gives a
	// later start's new file the same identity (found on Linux, 2026-12-09).
	proofPath string
	proof     string
	srv       *http.Server
	ln        net.Listener
}

// writeOpenProof makes a new proof in path, 0600, in place of any older
// one, and answers it.
func writeOpenProof(path string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	proof := tokenshape.OpenProofPrefix + hex.EncodeToString(b)
	_ = os.Remove(path)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, werr := f.WriteString(proof + "\n")
	if cerr := f.Close(); werr != nil || cerr != nil {
		_ = os.Remove(path)
		return "", errors.New("the proof could not be written")
	}
	return proof, nil
}

// readOpenProof is the proof in path, never through a link.
func readOpenProof(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 1<<10))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// listenOpenSocket makes the socket in home and serves it: link makes a new
// one-time sign-in link, and packed says whether the build holds the
// cockpit (cockpit.Packed; a test hands its own). say is why there is no
// socket, in fixed wording, when there is none; the service runs on
// without it.
func listenOpenSocket(home string, peer peerUID, packed bool, link func() string, logf func(string, ...any)) (s *openSocket, say string) {
	if peer == nil {
		return nil, openSocketNoOSHere
	}
	path := filepath.Join(home, openSocketFile)
	if len(path) > maxSocketPath {
		return nil, openSocketTooLong
	}
	// A socket a service that stopped uncleanly left is replaced; one that
	// answers belongs to a service still running on this data folder.
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return nil, openSocketInUse
	}
	proofPath := filepath.Join(home, openProofFile)
	proof, err := writeOpenProof(proofPath)
	if err != nil {
		return nil, openSocketNotMade
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		_ = os.Remove(proofPath)
		return nil, openSocketNotMade
	}
	// Go would remove the path on Close whatever is there by then: a later
	// start on this data folder may have made its own socket. close removes
	// it only while it is still this one.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	failed := func() (*openSocket, string) {
		ln.Close()
		_ = os.Remove(path)
		_ = os.Remove(proofPath)
		return nil, openSocketNotMade
	}
	// The data folder is 0700, so nobody else reaches it between the bind
	// and this; the mode is the second guard, the peer check the third.
	if err := os.Chmod(path, 0o600); err != nil {
		return failed()
	}
	info, err := os.Lstat(path)
	if err != nil {
		return failed()
	}
	s = &openSocket{path: path, info: info, proofPath: proofPath, proof: proof,
		ln: &ownerOnly{Listener: ln, peer: peer, uid: os.Getuid(), logf: logf}}
	s.srv = &http.Server{Handler: openHandler(proof, packed, link, logf), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = s.srv.Serve(s.ln) }()
	return s, ""
}

// close removes the proof and the socket if they are still this start's,
// then stops serving. What keeps a second start of this data folder out
// while this one runs is the store's lock, taken before listenOpenSocket
// and let go after close (start, shutdown); the checks here are for a
// proof or socket some other hand put in place. The proof is this start's
// while it holds this start's value; the socket's identity is safe to
// compare while it is bound, since its inode stays in use until it closes.
func (s *openSocket) close() {
	if s == nil {
		return
	}
	if got, err := readOpenProof(s.proofPath); err == nil && got == s.proof {
		_ = os.Remove(s.proofPath)
	}
	if now, err := os.Lstat(s.path); err == nil && os.SameFile(now, s.info) {
		_ = os.Remove(s.path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.srv.Shutdown(ctx)
}

// openHandler answers POST /code that carries proof, and refuses everything
// else. packed is whether the build holds the cockpit.
func openHandler(proof string, packed bool, link func() string, logf func(string, ...any)) http.Handler {
	refuse := func(w http.ResponseWriter, why string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": why})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost || r.URL.Path != openCodePath || r.URL.RawQuery != "" {
			refuse(w, openSocketOnly)
			return
		}
		var body OpenRequest
		if json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body) != nil ||
			subtle.ConstantTimeCompare([]byte(body.Proof), []byte(proof)) != 1 {
			logf("open.socket refused why=no_proof")
			refuse(w, openSocketNoProof)
			return
		}
		logf("open.socket code_made")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(OpenCode{Link: link(), NoCockpit: !packed})
	})
}

// ownerOnly passes on only connections whose peer is uid: any other is
// closed unread.
type ownerOnly struct {
	net.Listener
	peer peerUID
	uid  int
	logf func(string, ...any)
}

func (l *ownerOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		got, err := l.peer(c)
		if err == nil && got == l.uid {
			return c, nil
		}
		if err != nil {
			l.logf("open.socket refused why=no_peer")
		} else {
			l.logf("open.socket refused uid=%d", got)
		}
		c.Close()
	}
}

// askOpenSocket is agentbus open's side: POST /code on home's socket, with
// the proof read from the data folder.
func askOpenSocket(home string) (OpenCode, error) {
	path := filepath.Join(home, openSocketFile)
	proof, err := readOpenProof(filepath.Join(home, openProofFile))
	if err != nil {
		return OpenCode{}, errNoSocket
	}
	body, _ := json.Marshal(OpenRequest{Proof: proof})
	client := &http.Client{Timeout: openTimeout, Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// The host is a name only: the dial goes to the socket.
	resp, err := client.Post("http://agentbus"+openCodePath, "application/json", bytes.NewReader(body))
	if err != nil {
		return OpenCode{}, errNoSocket
	}
	defer resp.Body.Close()
	var got OpenCode
	if resp.StatusCode != http.StatusOK || json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 4<<10)).Decode(&got) != nil || got.Link == "" {
		return OpenCode{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	return got, nil
}

var errNoSocket = errors.New("no socket")

// listenOpen serves agentbus open's socket in home for s: each POST /code is
// a new one-time sign-in link to s's cockpit; packed says whether the
// build holds one. say is why there is none.
func (s *service) listenOpen(home string, peer peerUID, packed bool) (say string) {
	s.openSock, say = listenOpenSocket(home, peer, packed, func() string {
		return signInLink(s.addr, s.api.NewRecordedSignInCode())
	}, s.log.Printf)
	return say
}
