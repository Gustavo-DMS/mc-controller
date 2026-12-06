// Package mcping asks a Minecraft server for its status the way the game's
// server list does (Server List Ping). Unlike RCON, the server doesn't log it.
package mcping

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"
)

type Status struct {
	Online, Max int
	Names       []string // a sample of who's online; servers send at most ~12
	Version     string
}

// Ping runs one status request against addr (host:port).
func Ping(addr string, timeout time.Duration) (Status, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return Status{}, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return Status{}, err
	}
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return Status{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	// Handshake (protocol -1 = "just asking"), next state 1 = status.
	var hs []byte
	hs = appendVarInt(hs, 0x00)
	hs = appendVarInt(hs, -1)
	hs = appendVarInt(hs, len(host))
	hs = append(hs, host...)
	hs = binary.BigEndian.AppendUint16(hs, uint16(port))
	hs = appendVarInt(hs, 1)
	pkt := appendVarInt(nil, len(hs))
	pkt = append(pkt, hs...)
	pkt = append(pkt, 0x01, 0x00) // status request: length 1, id 0
	if _, err := conn.Write(pkt); err != nil {
		return Status{}, err
	}

	r := bufio.NewReader(conn)
	length, err := readVarInt(r)
	if err != nil {
		return Status{}, err
	}
	if length <= 0 || length > 1<<20 {
		return Status{}, fmt.Errorf("mcping: bad packet length %d", length)
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return Status{}, err
	}
	br := bufio.NewReader(&byteReader{b: body})
	if id, err := readVarInt(br); err != nil || id != 0 {
		return Status{}, errors.New("mcping: unexpected packet")
	}
	n, err := readVarInt(br)
	if err != nil || n < 0 {
		return Status{}, errors.New("mcping: bad string")
	}
	js := make([]byte, n)
	if _, err := io.ReadFull(br, js); err != nil {
		return Status{}, err
	}

	var resp struct {
		Version struct {
			Name string `json:"name"`
		} `json:"version"`
		Players struct {
			Max    int `json:"max"`
			Online int `json:"online"`
			Sample []struct {
				Name string `json:"name"`
			} `json:"sample"`
		} `json:"players"`
	}
	if err := json.Unmarshal(js, &resp); err != nil {
		return Status{}, fmt.Errorf("mcping: %w", err)
	}
	st := Status{Online: resp.Players.Online, Max: resp.Players.Max, Version: resp.Version.Name}
	for _, p := range resp.Players.Sample {
		st.Names = append(st.Names, p.Name)
	}
	return st, nil
}

func appendVarInt(b []byte, v int) []byte {
	u := uint32(int32(v))
	for {
		if u&^0x7f == 0 {
			return append(b, byte(u))
		}
		b = append(b, byte(u&0x7f|0x80))
		u >>= 7
	}
}

func readVarInt(r io.ByteReader) (int, error) {
	var v uint32
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		v |= uint32(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return int(int32(v)), nil
		}
	}
	return 0, errors.New("mcping: varint too long")
}

type byteReader struct {
	b []byte
	i int
}

func (r *byteReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
