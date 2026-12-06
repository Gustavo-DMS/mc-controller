package rcon

import (
	"net"
	"testing"
	"time"
)

// fakeServer speaks just enough RCON: like Minecraft, it answers auth with a
// type-2 packet (id -1 on a wrong password) and echoes commands.
func fakeServer(t *testing.T, password string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					id, typ, body, err := read(c)
					if err != nil {
						return
					}
					switch typ {
					case typeAuth:
						if body != password {
							id = -1
						}
						_ = write(c, id, typeAuthResponse, "")
					case typeCommand:
						_ = write(c, id, 0, "ran: "+body)
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func TestRun(t *testing.T) {
	addr := fakeServer(t, "secret")
	out, err := Run(addr, "secret", "list", time.Second)
	if err != nil || out != "ran: list" {
		t.Fatalf("got %q, %v", out, err)
	}
	if _, err := Run(addr, "wrong", "list", time.Second); err != ErrAuth {
		t.Fatalf("wrong password: got %v, want ErrAuth", err)
	}
}
