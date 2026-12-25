package main

import (
	"strings"
	"testing"
)

func TestListenLocalOnly(t *testing.T) {
	local := []string{
		"127.0.0.1:8080",
		"[::1]:8080",
		"localhost:8080",
		"127.0.0.1:0",
	}
	for _, addr := range local {
		if !listenLocalOnly(addr) {
			t.Errorf("%s 应判定为本机监听", addr)
		}
	}
	remote := []string{
		"0.0.0.0:8080",
		":8080",
		"[::]:8080",
		"192.168.1.10:8080",
		"10.0.0.5:8080",
		"8080",
		"",
	}
	for _, addr := range remote {
		if listenLocalOnly(addr) {
			t.Errorf("%s 不应判定为本机监听（会把匿名读写暴露出去）", addr)
		}
	}
}

func TestWebDAVRefusesAnonymousRemote(t *testing.T) {
	// 走 cmdWebDAV 的参数校验：对外地址 + 无认证时，必须在打开镜像之前就报错。
	err := cmdWebDAV([]string{"/nonexistent.mxfs", "--addr", "0.0.0.0:18080"})
	if err == nil {
		t.Fatal("对外地址 + 无认证应当拒绝")
	}
	if !strings.Contains(err.Error(), "--allow-anonymous") {
		t.Fatalf("报错要提示逃生开关，实际: %v", err)
	}
	if strings.Contains(err.Error(), "打开镜像") {
		t.Fatalf("应在打开镜像前就拦下，实际: %v", err)
	}
	// 只给本机时不该被这条守卫拦（会继续走到打开镜像并报文件不存在）
	err = cmdWebDAV([]string{"/nonexistent.mxfs", "--addr", "127.0.0.1:18080"})
	if err == nil || !strings.Contains(err.Error(), "打开镜像") {
		t.Fatalf("回环地址应放行到打开镜像这一步，实际: %v", err)
	}
	// 给了认证就该放行
	err = cmdWebDAV([]string{"/nonexistent.mxfs", "--addr", "0.0.0.0:18080", "--user", "u", "--http-pass", "p"})
	if err == nil || !strings.Contains(err.Error(), "打开镜像") {
		t.Fatalf("带认证应放行到打开镜像这一步，实际: %v", err)
	}
}
