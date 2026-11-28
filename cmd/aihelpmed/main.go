// Command aihelpmed is the resident daemon of the aihelpme tool: it listens
// on a unix socket, keeps the queue and the finished answers in memory, and
// calls the AI as jobs arrive — the way dockerd backs the docker cli.
// Nothing is persisted: state lives and dies with this process.
package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/HulnotHutu/dashscope-call/internal/aihelpme"
)

// main runs the daemon through four phases: Start (load config, claim the
// socket), Run (serve requests until the listener closes), Shutdown (stop
// accepting, cancel in-flight work) and Exit (0 after a clean stop, 1 on
// any failure).
func main() {
	// 启动（Start）：初始化配置、单实例检查、创建 Unix Socket、内存队列随 Daemon 建立
	aihelpme.SetupLogging()

	// 信号注册必须先于 Listen：socket 创建到 Serve 之间存在被 SIGTERM
	// 击中默认处理的窗口（实测表现为 exit 143 而非干净退出）。
	// channel 带缓冲(1)，goroutine 尚未读走前到达的信号也会排队。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	cfg, err := aihelpme.LoadConfig()
	if err != nil {
		slog.Error("config load failed", "err", err)
		os.Exit(1)
	}
	// 当前用户空间的 /run 运行时 or /tmp 临时目录存放 Unix 域套接字
	sock := aihelpme.SocketPath()
	// 测试连接发现已经存在
	if conn, err := net.Dial("unix", sock); err == nil {
		conn.Close()
		slog.Warn("another daemon instance is running", "socket", sock)
		os.Exit(1)
	}
	_ = os.Remove(sock) // stale socket file left by a previous run
	// 监听 unix 管道
	ln, err := net.Listen("unix", sock)
	if err != nil {
		slog.Error("listen failed", "socket", sock, "err", err)
		os.Exit(1)
	}
	slog.Info("daemon started",
		"socket", sock,
		"pid", os.Getpid(),
		"workspace", cfg.WorkspaceID,
		"model", cfg.Model,
		"quota_db", cfg.QuotaDB,
		"call_timeout", cfg.CallTimeout.String())

	d := aihelpme.NewDaemon(cfg)
	d.HookModelActivated(cfg.Model) // 启动即对配置模型触发用完即停 hook
	// 运行（Run）：Serve 阻塞处理请求，worker 消费内存队列
	go func() {
		s := <-sig
		// 停止（Shutdown）：先关 listener 停收新请求，再取消在途任务——
		// 保证在 TimeoutStopSec 窗口内走干净路径而非被 SIGKILL
		slog.Info("shutdown requested", "signal", s.String())
		ln.Close()
		d.Shutdown()
	}()
	// Serve 返回 ErrServerClosed 或 listener 关闭引发的 net.ErrClosed 都属正常退出
	if err := d.Serve(ln); err != nil &&
		!errors.Is(err, http.ErrServerClosed) &&
		!errors.Is(err, net.ErrClosed) {
		slog.Error("serve exited", "err", err)
		os.Exit(1)
	}
	slog.Info("daemon stopped") // 退出（Exit）：正常停机路径，退出码 0；上面各失败路径为 1
}
