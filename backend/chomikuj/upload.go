package chomikuj

import (
	"strconv"
	"strings"
)

// crc32String formats a CRC32 the way the API wants it: lowercase hex with
// no zero padding, like Python's format(crc, "x").
func crc32String(sum uint32) string {
	return strconv.FormatUint(uint64(sum), 16)
}

// normaliseCRC converts a zero-padded hex CRC32 (as rclone's hash.CRC32
// gives) to the API form: lowercase with the leading zeros stripped.
func normaliseCRC(s string) string {
	s = strings.TrimLeft(strings.ToLower(s), "0")
	if s == "" {
		return "0"
	}
	return s
}
