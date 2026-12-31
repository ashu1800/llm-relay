//go:build windows

package main

// watchReloadSignal 在 Windows 上是空实现：没有 SIGUSR2，也没有可用的
// 套接字交接（upgrade.Supported() 恒为 false），install.sh 也不在 Windows 上跑。
// 保留同签名让 main.go 无需按平台分支。
func watchReloadSignal(fn func()) (stop func()) {
	return func() {}
}
