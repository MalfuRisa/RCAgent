package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/engine"
	"github.com/MalfuRisa/RCAgent-Go/internal/replay"
)

func main() {
	if err := entry(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		writeLine(os.Stdout, contract.Object{"execution_status": "execution_error", "answer_status": "none", "error": err.Error()})
		os.Exit(1)
	}
}

func entry(args []string, in io.Reader, out, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("rcagent", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	chat := flags.Bool("chat", false, "开启多轮交互 (/exit 退出)")
	incident := flags.String("incident-id", "", "续查已有调查")
	webMode := flags.Bool("web", false, "启动本机网页")
	port := flags.Int("port", 8765, "本地网页端口")
	fixtures := flags.String("replay", "", "离线案例根目录（offline-data 或 cases）")
	useModel := flags.Bool("replay-live-model", false, "回放时调用环境变量配置的大模型")
	flags.Usage = func() {
		fmt.Fprintln(diagnostics, "rcagent [--incident-id ID] OUTPUT INPUT\nrcagent --chat [--incident-id ID] [OUTPUT_ROOT]\nrcagent --web [--port PORT]\nrcagent --replay FIXTURES [--replay-live-model] [OUTPUT]")
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if *fixtures != "" {
		if flags.NArg() > 1 || *chat || *webMode || *incident != "" {
			flags.Usage()
			return errors.New("回放模式只接受一个输出目录")
		}
		output := filepath.Join("var", "replay", contract.ID("replay"))
		if flags.NArg() == 1 {
			output = flags.Arg(0)
		}
		result, err := replay.Run(ctx, *fixtures, output, *useModel, out)
		writeLine(out, contract.Object{"passed": result.Passed, "total": result.Total, "output": result.Output})
		return err
	}
	if *useModel || (*webMode && (flags.NArg() != 0 || *chat || *incident != "")) || (!*webMode && ((*chat && flags.NArg() > 1) || (!*chat && flags.NArg() != 2))) {
		flags.Usage()
		return errors.New("参数不符合用法")
	}
	conf, err := config.Load()
	if err != nil {
		return err
	}
	service, err := engine.New(ctx, conf, engine.Options{})
	if err != nil {
		return err
	}
	defer service.Close()
	if *webMode {
		return serve(ctx, service, *port, out)
	}
	if *chat {
		root := filepath.Join(conf.Workspace, "chat")
		if flags.NArg() == 1 {
			root = flags.Arg(0)
		}
		return chatLoop(ctx, service, root, *incident, in, out)
	}
	started := time.Now()
	data, err := os.ReadFile(flags.Arg(1))
	if err != nil {
		return err
	}
	var input contract.Input
	if err = contract.Decode(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &input); err != nil || input == nil {
		return errors.New("任务输入必须是一个 JSON 对象")
	}
	if *incident != "" {
		input["incident_id"] = *incident
	}
	_, err = runTurn(ctx, service, flags.Arg(0), input, out, started)
	return err
}

func runTurn(ctx context.Context, service *engine.Service, output string, input contract.Input, out io.Writer, start time.Time) (engine.Delivery, error) {
	if _, err := os.Lstat(output); err == nil {
		return engine.Delivery{}, errors.New("请使用新的输出目录。")
	} else if !os.IsNotExist(err) {
		return engine.Delivery{}, err
	}
	admitted, err := service.Admit(ctx, input)
	if err != nil {
		return engine.Delivery{}, err
	}
	result, err := service.Execute(ctx, admitted, input, output, func(event archive.Event) { writeLine(out, event) })
	redactor := archive.NewRedactor(service.Config.Secrets()...)
	if err != nil {
		return result, errors.New(redactor.Text(err.Error()))
	}
	summary := result.Summary()
	writeLine(out, summary)
	fmt.Fprintln(out, result.Report.Body)
	elapsed := time.Since(start).Seconds()
	if !admitted.New {
		if err := os.MkdirAll(output, 0700); err != nil {
			return result, err
		}
		ret := result.Summary()
		ret["body"] = result.Report.Body
		if err := archive.WriteJSON(filepath.Join(output, "return-receipt.json"), ret, redactor); err != nil {
			return result, err
		}
	}
	if err = archive.WriteJSON(filepath.Join(output, "response-completed.json"), contract.Object{"elapsed_seconds": elapsed,
		"within_300_seconds": elapsed <= 300, "meaning": "CLI input loaded through complete stdout output"}, redactor); err != nil {
		fmt.Fprintln(os.Stderr, redactor.Text(err.Error()))
	}
	return result, nil
}

func chatLoop(ctx context.Context, s *engine.Service, root, incident string, in io.Reader, out io.Writer) error {
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 128<<10)
	for ctx.Err() == nil {
		fmt.Fprint(out, "你 > ")
		if !scan.Scan() {
			break
		}
		question := strings.TrimSpace(scan.Text())
		if question == "/exit" || question == "/quit" {
			break
		}
		if question == "" {
			continue
		}
		input := contract.Input{"incident_text": question}
		if incident != "" {
			input["incident_id"] = incident
		}
		result, err := runTurn(ctx, s, filepath.Join(root, contract.ID("turn")), input, out, time.Now())
		if err != nil {
			writeLine(out, contract.Object{"execution_status": "execution_error", "error": err.Error()})
			continue
		}
		if result.IncidentID != "" {
			incident = result.IncidentID
		}
	}
	return scan.Err()
}

func writeLine(out io.Writer, value any) {
	if data, err := contract.JSON(value); err == nil {
		fmt.Fprintln(out, string(data))
	}
}
