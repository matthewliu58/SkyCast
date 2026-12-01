//go:build !darwin && !linux

package nodeagent

// hostMemTotal 其他平台暂不采集主机内存。
func hostMemTotal() uint64 { return 0 }
