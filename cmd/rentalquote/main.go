// Command rentalquote 启动器材租赁固定版本选价的本机 HTTP 服务。
//
// 用法:
//
//	rentalquote -addr :8080 -state data/state.json
//
// 状态文件可选；不指定时纯内存运行，重启后历史不保留（报价单/订单快照仍可在进程存活期回放）。
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"example.com/feedback/task-45669"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "监听地址")
	statePath := flag.String("state", "", "状态持久化 JSON 文件路径（可选）")
	flag.Parse()

	svc, err := rentalquote.NewService(*statePath)
	if err != nil {
		log.Fatalf("初始化服务失败: %v", err)
	}
	log.Printf("rentalquote 服务监听 %s（状态文件 %q）", *addr, *statePath)
	srv := &http.Server{Addr: *addr, Handler: svc.Handler()}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
