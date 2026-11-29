// Command aihelpme is the cli of the terminal AI Q&A tool: with input (a
// question argument or piped stdin) it sends the question to aihelpmed;
// without input it prints the newest answer. The AI calls happen in the
// daemon (aihelpmed), which is spawned on demand. This file owns the whole
// cli surface: input detection, question assembly, output formatting, and
// exit codes.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
	"github.com/HulnotHutu/dashscope-call/internal/infrastructure/socketrpc"
)

// verbose enables detailed error output (-v/--verbose): the wrapped cause,
// e.g. the raw connection error, is printed on a separate line below the
// concise error.
var verbose bool

func main() {
	// -v/--verbose 是全局开关，从参数中剥离、不进入问题文本
	var args []string
	for _, a := range os.Args[1:] {
		switch a {
		case "-v", "--verbose":
			verbose = true
		default:
			args = append(args, a)
		}
	}
	// --help/-h 优先于「有输入即提问」规则
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		usage()
		return
	}
	// 有输入（位置参数或管道 stdin）即向 ai 提问；无输入即取最新回答。
	if len(args) > 0 || hasPipedStdin() {
		exit(runPut(args))
		return
	}
	exit(runGet())
}

// usage 打印用法说明（--help/-h 触发）。
func usage() {
	fmt.Fprint(os.Stdout, `用法：
  aihelpme "问题"              向 ai 提问（stream 模式逐字输出；阻塞模式短问题等待至多 5s）
  cat 文档 | aihelpme "总结"   管道内容拼在问题后
  aihelpme                     取最新一次的回答（未就绪会提示稍等）
  aihelpme -v                  详细模式：错误时附带底层原因（可与任一用法组合）
  aihelpme --help              本说明
`)
}

// hasPipedStdin reports whether stdin is a pipe or file rather than a
// terminal, i.e. whether the caller piped a document into us.
func hasPipedStdin() bool {
	stat, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return stat.Mode()&os.ModeCharDevice == 0
}

// exit reports an error with status 1; nil returns quietly with status 0.
// The error line itself stays concise; with -v the wrapped cause (the raw
// connection error) follows on a "详细" line.
func exit(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误："+err.Error())
		if verbose {
			if cause := errors.Unwrap(err); cause != nil {
				fmt.Fprintln(os.Stderr, "详细："+cause.Error())
			}
		}
		os.Exit(1)
	}
}

// runPut validates and assembles the question and hands it to the daemon.
// Blocking mode: it waits up to five seconds, short questions print their
// answer right here, longer ones leave a wait hint on stderr. Stream mode:
// the answer is printed as it is generated.
func runPut(args []string) error {
	question, err := readQuestion(args)
	if err != nil {
		return err
	}
	streamed := false
	res, err := socketrpc.Ask(question, func(delta string) {
		streamed = true
		fmt.Print(delta)
	})
	if err != nil {
		return err
	}
	if res == nil {
		fmt.Fprintln(os.Stderr, "仍在处理中，稍后运行 aihelpme 取回答")
		return nil
	}
	if res.Err != "" {
		return fmt.Errorf("任务失败：%s", res.Err)
	}
	if streamed {
		if !strings.HasSuffix(res.Answer, "\n") {
			fmt.Println()
		}
		return nil
	}
	return printResult(res)
}

// runGet fetches the newest finished answer: a wait hint when nothing is
// ready yet, the failure reason when the job failed, and otherwise the
// answer alone on stdout so it can be piped on.
func runGet() error {
	res, err := socketrpc.Fetch()
	if err != nil {
		return err
	}
	if res == nil {
		return fmt.Errorf("稍等片刻再取")
	}
	return printResult(res)
}

// printResult writes the outcome for the user: the failure reason as an
// error, or the answer alone on stdout so it can be piped on.
func printResult(res *job.Job) error {
	if res.Err != "" {
		return fmt.Errorf("任务失败：%s", res.Err)
	}
	if !strings.HasSuffix(res.Answer, "\n") {
		res.Answer += "\n"
	}
	fmt.Print(res.Answer)
	return nil
}

// readQuestion assembles the question text: the words following -a, plus
// the piped stdin when present (appended between --- markers, matching the
// retired shell script).
func readQuestion(args []string) (string, error) {
	stat, err := os.Stdin.Stat()
	if err != nil {
		return "", err
	}
	piped := stat.Mode()&os.ModeCharDevice == 0
	question := strings.Join(args, " ")
	if piped {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		if question == "" {
			question = string(data)
		} else {
			question = question + "\n---\n" + string(data) + "\n---"
		}
	}
	if strings.TrimSpace(question) == "" {
		return "", fmt.Errorf("问题为空（输入为空管道或仅空白字符）")
	}
	return question, nil
}
