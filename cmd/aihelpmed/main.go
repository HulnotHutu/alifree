// Command aihelpmed is the resident daemon of the aihelpme tool: it listens
// on a unix socket, keeps the queue and the finished answers in memory, and
// calls the AI as jobs arrive — the way dockerd backs the docker cli.
// Nothing is persisted: state lives and dies with this process.
//
// main 是组合根：构造数据交互层实现（推理执行器、quota 快照、任务存储），
// 注入应用层服务，再把服务交给 HTTP 控制层。进程按四阶段运行：
// Start（加载配置、占用 socket）、Run（服务请求）、Shutdown（SIGTERM：
// 停止接收、取消在途任务）、Exit（干净停机 0，任何失败非零）。
package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/infrastructure/ai"
	"github.com/HulnotHutu/dashscope-call/internal/infrastructure/persistence"
	"github.com/HulnotHutu/dashscope-call/internal/interfaces/http"
)

func main() {
	// 启动（Start）：初始化配置、单实例检查、创建 Unix Socket、内存队列随服务建立
	setupLogging()

	// 信号注册必须先于 Listen：socket 创建到 Serve 之间存在被 SIGTERM
	// 击中默认处理的窗口（实测表现为 exit 143 而非干净退出）。
	// channel 带缓冲(1)，goroutine 尚未读走前到达的信号也会排队。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	cfg, err := config.LoadConfig()
	if err != nil {
		slog.Error("config load failed", "err", err)
		os.Exit(1)
	}
	// 当前用户空间的 /run 运行时 or /tmp 临时目录存放 Unix 域套接字
	sock := config.SocketPath()
	// 测试连接发现已经存在
	if conn, err := net.Dial("unix", sock); err == nil {
		conn.Close()
		slog.Warn("another daemon instance is running", "socket", sock)
		os.Exit(1)
	}
	_ = os.Remove(sock) // stale socket file left by a previous run
	ln, err := net.Listen("unix", sock)
	if err != nil {
		slog.Error("listen failed", "socket", sock, "err", err)
		os.Exit(1)
	}

	// 组合根：数据交互层实现注入应用层服务
	d := application.NewDaemon(cfg,
		ai.New(cfg),
		persistence.NewQuotaSnapshotRepo(cfg.QuotaDB),
		persistence.NewMemoryJobRepository(),
		ai.NewConsoleProtectionProbe())
	d.Model.OnModelActivated(cfg.Model) // 启动即对配置模型触发用完即停 hook
	// daemon started = 配置加载、socket 绑定、内存队列初始化全部完成，
	// 但尚未进入 Accept 循环——不表示服务已可处理请求
	slog.Info("daemon started",
		"socket", sock,
		"pid", os.Getpid(),
		"workspace", cfg.WorkspaceID,
		"model", cfg.Model,
		"quota_db", cfg.QuotaDB,
		"call_timeout", cfg.CallTimeout.String())

	// 运行（Run）：Serve 阻塞处理请求，worker 消费内存队列
	go func() {
		s := <-sig
		// 停止（Shutdown）：先关 listener 停收新请求，再取消在途任务——
		// 保证在 TimeoutStopSec 窗口内走干净路径而非被 SIGKILL
		slog.Info("shutdown requested", "signal", s.String())
		ln.Close()
		d.Job.Shutdown()
	}()
	// service ready = 即将进入 Accept 循环；从这条日志起服务可用
	slog.Info("service ready")
	// Serve 返回 ErrServerClosed 或 listener 关闭引发的 net.ErrClosed 都属正常退出
	if err := (&http.Server{Handler: httphandler.NewMux(d.Job, d.Model, cfg)}).Serve(ln); err != nil &&
		!errors.Is(err, http.ErrServerClosed) &&
		!errors.Is(err, net.ErrClosed) {
		slog.Error("serve exited", "err", err)
		os.Exit(1)
	}
	slog.Info("daemon stopped") // 退出（Exit）：正常停机路径，退出码 0；上面各失败路径为 1
}

// setupLogging 安装 daemon 的全局 logger：JSON 到 stderr、含来源、
// 级别取自 AIHELPME_LOG_LEVEL（debug/info/warn/error，默认 info）。
func setupLogging() {
	var level slog.Level
	switch strings.ToLower(os.Getenv("AIHELPME_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	h := slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level, AddSource: true})
	slog.SetDefault(slog.New(h))
}
