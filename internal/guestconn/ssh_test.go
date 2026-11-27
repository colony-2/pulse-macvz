package guestconn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestCancellationClosesBlockedSSHHandshake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	local, remote := net.Pipe()
	defer remote.Close()
	dialed := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := Exec(ctx, func(context.Context) (net.Conn, error) { close(dialed); return local, nil }, "user", "password", nil, []byte("private lease"))
		done <- err
	}()
	<-dialed
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, Err) || !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "private lease") {
			t.Fatalf("missing cause or leaked script: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("SSH handshake ignored cancellation")
	}
}

func TestDiagnosticDialAndHostKeyCauses(t *testing.T) {
	raw := errors.New("dial fixture\n\"original cause\"")
	_, e := Exec(t.Context(), func(context.Context) (net.Conn, error) { return nil, raw }, "fixture", "fixture", nil, []byte("PRIVATE-SCRIPT"))
	if !errors.Is(e, raw) || !errors.Is(e, Err) || !strings.Contains(e.Error(), raw.Error()) {
		t.Fatal(e)
	}
	local, remote := net.Pipe()
	defer remote.Close()
	_, e = Exec(t.Context(), func(context.Context) (net.Conn, error) { return local, nil }, "fixture", "fixture", []byte("not-an-authorized-key"), []byte("PRIVATE-SCRIPT"))
	if e == nil || !strings.Contains(e.Error(), "parse host key") || strings.Contains(e.Error(), "PRIVATE-SCRIPT") {
		t.Fatal(e)
	}
}

func TestDiagnosticHostVerificationCause(t *testing.T) {
	_, private, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	signer, e := ssh.NewSignerFromKey(private)
	if e != nil {
		t.Fatal(e)
	}
	_, other, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	wrong, e := ssh.NewSignerFromKey(other)
	if e != nil {
		t.Fatal(e)
	}
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, e := listener.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		ssh.NewServerConn(conn, config)
	}()
	_, e = Exec(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	}, "fixture", "fixture", ssh.MarshalAuthorizedKey(wrong.PublicKey()), []byte("PRIVATE-SCRIPT"))
	if !errors.Is(e, Err) || !strings.Contains(e.Error(), "host key mismatch") || strings.Contains(e.Error(), "PRIVATE-SCRIPT") {
		t.Fatal(e)
	}
	<-done
}

func TestFastSSHCommandFailureReturnsDrainedOutput(t *testing.T) {
	_, private, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := ssh.NewSignerFromKey(private)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		cc, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		defer cc.Close()
		go ssh.DiscardRequests(requests)
		next, ok := <-channels
		if !ok {
			return
		}
		ch, reqs, err := next.Accept()
		if err != nil {
			return
		}
		defer ch.Close()
		for req := range reqs {
			if req.Type != "exec" {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			// This is the combined output of a bootstrap script using exec 2>&1.
			ch.Write([]byte("FIRST STDOUT\nLAST STDERR\n"))
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{7}))
			return
		}
	}()
	out, err := Exec(t.Context(), func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	}, "user", "password", ssh.MarshalAuthorizedKey(signer.PublicKey()), nil)
	<-done
	var exit *ssh.ExitError
	if !errors.As(err, &exit) || exit.ExitStatus() != 7 || string(out) != "FIRST STDOUT\nLAST STDERR\n" || strings.Contains(err.Error(), "LAST STDERR") {
		t.Fatal(string(out), err)
	}
}
func TestOutputLimitRetainsPrefix(t *testing.T) {
	var b output
	input := []byte(strings.Repeat("x", (1<<20)+10))
	n, err := b.Write(input)
	if n != 1<<20 || !errors.Is(err, ErrOutputLimit) || b.Len() != 1<<20 {
		t.Fatal(n, err, b.Len())
	}
}
