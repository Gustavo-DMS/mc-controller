// Package rcon is a minimal Source RCON client: authenticate, run one command.
package rcon

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	typeAuth         = 3
	typeAuthResponse = 2
	typeCommand      = 2
	maxPacket        = 4096 + 14
)

var ErrAuth = errors.New("rcon: authentication failed")

// Run connects to addr, logs in and runs one command, returning its output.
func Run(addr, password, command string, timeout time.Duration) (string, error) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if err := write(conn, 1, typeAuth, password); err != nil {
		return "", err
	}
	// Source servers send an empty response before the auth result; Minecraft
	// sends only the result. The result's id is -1 on a wrong password.
	for {
		id, typ, _, err := read(conn)
		if err != nil {
			return "", err
		}
		if typ == typeAuthResponse {
			if id == -1 {
				return "", ErrAuth
			}
			break
		}
	}
	if err := write(conn, 2, typeCommand, command); err != nil {
		return "", err
	}
	_, _, body, err := read(conn)
	return body, err
}

func write(w io.Writer, id, typ int32, body string) error {
	if len(body) > 1446 {
		return errors.New("rcon: command too long")
	}
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, int32(len(body)+10))
	_ = binary.Write(&buf, binary.LittleEndian, id)
	_ = binary.Write(&buf, binary.LittleEndian, typ)
	buf.WriteString(body)
	buf.Write([]byte{0, 0})
	_, err := w.Write(buf.Bytes())
	return err
}

func read(r io.Reader) (id, typ int32, body string, err error) {
	var size int32
	if err = binary.Read(r, binary.LittleEndian, &size); err != nil {
		return
	}
	if size < 10 || size > maxPacket {
		err = fmt.Errorf("rcon: bad packet size %d", size)
		return
	}
	b := make([]byte, size)
	if _, err = io.ReadFull(r, b); err != nil {
		return
	}
	id = int32(binary.LittleEndian.Uint32(b[0:4]))
	typ = int32(binary.LittleEndian.Uint32(b[4:8]))
	body = string(bytes.TrimRight(b[8:], "\x00"))
	return
}
