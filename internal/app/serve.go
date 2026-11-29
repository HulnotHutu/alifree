package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/HulnotHutu/dashscope-call/internal/bailian"
	"github.com/HulnotHutu/dashscope-call/internal/store"
)

func NewServeCmd() *cobra.Command {
	var (
		host    string
		port    int
		dbPath  string
		envFile string
		open    bool
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "启动本地额度看板网页",
		Example: `  quota serve                 # http://127.0.0.1:8377
  quota serve --port 9000 --open`,
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := store.Open(dbPath)
			if err != nil {
				return err
			}
			defer st.Close()
			srv := &server{store: st, envFile: envFile}

			addr := host + ":" + fmt.Sprint(port)
			httpSrv := &http.Server{
				Addr:              addr,
				Handler:           srv.Mux(),
				ReadHeaderTimeout: 10 * time.Second,
			}

			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			errCh := make(chan error, 1)
			go func() { errCh <- httpSrv.ListenAndServe() }()

			url := "http://" + addr + "/"
			fmt.Fprintf(cmd.ErrOrStderr(), "额度看板：%s（数据库 %s，Ctrl+C 退出）\n", url, dbPath)
			if open {
				_ = exec.Command("xdg-open", url).Start()
			}

			select {
			case err := <-errCh:
				return err
			case <-ctx.Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				return httpSrv.Shutdown(shutdownCtx)
			}
		},
	}
	cmd.Flags().StringVar(&host, "host", "127.0.0.1", "监听地址（默认只绑定本机）")
	cmd.Flags().IntVar(&port, "port", 8377, "监听端口")
	cmd.Flags().StringVar(&dbPath, "db", DefaultDBPath(), "SQLite 库文件路径")
	cmd.Flags().StringVar(&envFile, "env-file", DefaultEnvFile(), "AK/SK 凭证文件")
	cmd.Flags().BoolVar(&open, "open", false, "启动后打开浏览器")
	return cmd
}

// server 是看板的 HTTP 服务；凭证只在服务端进程内使用，不会发给浏览器。
type server struct {
	store   *store.Store
	envFile string
}

func (s *server) Mux() http.Handler {
	Mux := http.NewServeMux()
	Mux.HandleFunc("GET /", s.HandlePage)
	Mux.HandleFunc("GET /playground", s.HandlePlayground)
	Mux.HandleFunc("GET /static/echarts.min.js", s.HandleEcharts)
	Mux.HandleFunc("GET /api/quota", s.HandleQuota)
	Mux.HandleFunc("GET /api/history", s.HandleHistory)
	Mux.HandleFunc("GET /api/key-status", s.HandleKeyStatus)
	Mux.HandleFunc("POST /api/infer/chat", s.HandleInferChat)
	Mux.HandleFunc("POST /api/infer/embeddings", s.HandleInferEmbeddings)
	Mux.HandleFunc("POST /api/infer/imagegen", s.HandleInferImageGen)
	Mux.HandleFunc("POST /api/refresh", s.HandleRefresh)
	return Mux
}

// HandlePlayground 返回模型测试台页面。
func (s *server) HandlePlayground(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(PlaygroundHTML())
}

func (s *server) HandleEcharts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(EchartsJS())
}

// HandleHistory 返回最近抓取记录，供历史趋势图使用。
func (s *server) HandleHistory(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.History(200)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if runs == nil {
		runs = []store.RunInfo{}
	}
	WriteJSON(w, http.StatusOK, runs)
}

func (s *server) HandlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		WriteError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(DashboardHTML())
}

// apiEnvelope 与看板前端的 JSON 契约。
type apiEnvelope struct {
	OK    bool              `json:"ok"`
	Error string            `json:"error,omitempty"`
	Data  *bailian.Snapshot `json:"data,omitempty"`
	Meta  *apiMeta          `json:"meta,omitempty"`
}

type apiMeta struct {
	DB          string   `json:"db"`
	SnapshotID  int64    `json:"snapshotId,omitempty"`
	AgeHours    *float64 `json:"AgeHours,omitempty"`
	Credentials bool     `json:"credentials"`
}

func (s *server) HandleQuota(w http.ResponseWriter, r *http.Request) {
	meta := &apiMeta{DB: s.store.DBPath, Credentials: LoadCredentials(s.envFile).Complete()}
	id, snap, err := s.store.Latest()
	if err != nil {
		WriteJSON(w, http.StatusOK, apiEnvelope{
			OK:    false,
			Error: err.Error() + "。先运行 `quota fetch --save` 抓取一次，或配置凭证后在页面里刷新。",
			Meta:  meta,
		})
		return
	}
	meta.SnapshotID = id
	if age, ok := AgeHours(snap.FetchedAt); ok {
		meta.AgeHours = &age
	}
	WriteJSON(w, http.StatusOK, apiEnvelope{OK: true, Data: snap, Meta: meta})
}

func (s *server) HandleRefresh(w http.ResponseWriter, r *http.Request) {
	creds := LoadCredentials(s.envFile)
	if !creds.Complete() {
		WriteJSON(w, http.StatusOK, apiEnvelope{
			OK:    false,
			Error: fmt.Sprintf("缺少凭证，无法刷新。请在 %s 写入 ALIBABA_CLOUD_ACCESS_KEY_ID / ALIBABA_CLOUD_ACCESS_KEY_SECRET（见 README），保存后直接再点刷新即可，无需重启。", s.envFile),
			Meta:  &apiMeta{DB: s.store.DBPath, Credentials: false},
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 240*time.Second)
	defer cancel()
	snap, err := bailian.NewClient(creds.AK, creds.SK, creds.STS).Snapshot(ctx)
	if err != nil {
		WriteJSON(w, http.StatusOK, apiEnvelope{
			OK:    false,
			Error: "抓取失败：" + err.Error(),
			Meta:  &apiMeta{DB: s.store.DBPath, Credentials: true},
		})
		return
	}
	id, err := s.store.SaveSnapshot(snap)
	if err != nil {
		WriteJSON(w, http.StatusOK, apiEnvelope{OK: false, Error: "保存失败：" + err.Error()})
		return
	}
	zero := 0.0
	WriteJSON(w, http.StatusOK, apiEnvelope{
		OK:   true,
		Data: snap,
		Meta: &apiMeta{DB: s.store.DBPath, SnapshotID: id, AgeHours: &zero, Credentials: true},
	})
}

func AgeHours(fetchedAt string) (float64, bool) {
	t, err := time.Parse(time.RFC3339, fetchedAt)
	if err != nil {
		return 0, false
	}
	return time.Since(t).Hours(), true
}

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = EncodeJSON(w, v)
}

// EncodeJSON 输出缩进、非 HTML 转义的 JSON。
func EncodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]any{"ok": false, "error": msg})
}
