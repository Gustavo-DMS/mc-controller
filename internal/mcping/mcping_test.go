package mcping

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

// fakeServer answers one status request the way Minecraft does.
func fakeServer(t *testing.T, status any) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		for i := 0; i < 2; i++ { // handshake, then status request
			n, err := readVarInt(r)
			if err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return
			}
		}
		js, _ := json.Marshal(status)
		body := appendVarInt(nil, 0)
		body = appendVarInt(body, len(js))
		body = append(body, js...)
		_, _ = c.Write(append(appendVarInt(nil, len(body)), body...))
	}()
	return ln.Addr().String()
}

func TestPing(t *testing.T) {
	addr := fakeServer(t, map[string]any{
		"version":     map[string]any{"name": "26.3", "protocol": 777},
		"players":     map[string]any{"max": 20, "online": 2, "sample": []any{map[string]string{"name": "Steve", "id": "x"}, map[string]string{"name": "Alex", "id": "y"}}},
		"description": "hi",
	})
	st, err := Ping(addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Online != 2 || st.Max != 20 || st.Version != "26.3" || len(st.Names) != 2 || st.Names[0] != "Steve" {
		t.Errorf("got %+v", st)
	}
}

func TestVarInt(t *testing.T) {
	for _, v := range []int{0, 1, 127, 128, 25565, -1, 2147483647} {
		b := appendVarInt(nil, v)
		got, err := readVarInt(bufio.NewReader(&byteReader{b: b}))
		if err != nil || got != v {
			t.Errorf("%d: got %d, %v", v, got, err)
		}
	}
}
