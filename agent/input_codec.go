package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"unicode/utf16"
)

// DataOutputStream.writeUTF uses modified UTF-8, including surrogate pairs and an escaped NUL.
func writeJavaUTF(dst *bytes.Buffer, s string) error {
	// Most input fields are short ASCII numbers or key names.
	if len(s) > 65535 {
		return errors.New("bridge argument is too long")
	}
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] == 0 || s[i] >= 128 {
			ascii = false
			break
		}
	}
	if ascii {
		dst.WriteByte(byte(len(s) >> 8))
		dst.WriteByte(byte(len(s)))
		dst.WriteString(s)
		return nil
	}
	encoded := make([]byte, 0, len(s))
	for _, c := range utf16.Encode([]rune(s)) {
		switch {
		case c > 0 && c <= 0x7f:
			encoded = append(encoded, byte(c))
		case c <= 0x7ff:
			encoded = append(encoded, byte(0xc0|(c>>6)), byte(0x80|(c&0x3f)))
		default:
			encoded = append(encoded, byte(0xe0|(c>>12)), byte(0x80|((c>>6)&0x3f)), byte(0x80|(c&0x3f)))
		}
	}
	if len(encoded) > 65535 {
		return errors.New("bridge argument is too long")
	}
	binary.Write(dst, binary.BigEndian, uint16(len(encoded)))
	dst.Write(encoded)
	return nil
}

// Wire format shared with Main.serveInput: the opcode fixes the field count.
// Coordinates, key names and text have already passed inputEvent.arguments.
func inputFrame(buf *bytes.Buffer, args []string, ws, geometry string) error {
	if len(args) < 4 || args[1] != ws || geometry == "" {
		return errors.New("invalid input scope")
	}
	var opcode byte
	var fields []string
	switch {
	case args[0] == "pointer" && len(args) == 5 && args[2] == geometry:
		opcode, fields = 1, args[3:]
	case args[0] == "scroll" && len(args) == 4 && args[2] == geometry:
		opcode, fields = 2, args[3:]
	case args[0] == "key" && len(args) == 5 && args[4] == geometry:
		opcode, fields = 3, args[2:4]
	case args[0] == "insert" && len(args) == 4 && args[3] == geometry:
		opcode, fields = 4, args[2:3]
	default:
		return errors.New("invalid input frame")
	}
	buf.Reset()
	buf.WriteByte(opcode)
	for _, field := range fields {
		if err := writeJavaUTF(buf, field); err != nil {
			return err
		}
	}
	return nil
}
