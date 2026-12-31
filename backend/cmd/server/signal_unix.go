//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// watchReloadSignal 监听 SIGUSR2：收到后调用 fn（触发无感交接），返回停止函数。
//
// 为什么用 SIGUSR2 而不是 HTTP 接口：deploy/install.sh 升级部署时手里
// 没有管理台凭据（用户可能已设 2FA / 自设密钥），不能调用需要认证的
// /system/restart；信号是 systemd 环境下最直接的本机触发方式，
// nginx 等热升级也是这么做的。调用方（main）只在支持无感交接的环境
// 才真正触发，避免终端直接运行时被这个信号误退。
//
// 必须用 signal.Notify 接管：不接管时 SIGUSR2 的默认动作是终止进程 ——
// 那样 install.sh 发信号会变成一次没有排空的硬杀。
func watchReloadSignal(fn func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR2)
	go func() {
		for range ch {
			fn()
		}
	}()
	return func() { signal.Stop(ch) }
}
