//go:build darwin

package nodeagent

import (
	"encoding/binary"
	"syscall"
)

// hostMemTotal 通过 sysctl hw.memsize 取主机物理内存总量。
// 注意：Sysctl 会截掉尾部零字节，需补零到 8 字节再解码。
func hostMemTotal() uint64 {
	v, err := syscall.Sysctl("hw.memsize")
	if err != nil || len(v) == 0 || len(v) > 8 {
		return 0
	}
	var buf [8]byte
	copy(buf[:], v)
	return binary.LittleEndian.Uint64(buf[:])
}
