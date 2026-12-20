package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
	"golang.org/x/term"
)

const workdirEnv = "GOGO_WORKDIR"

const usage = `用法：gogo [旗標] [程式 [參數...]]
       gogo image <子指令>              管理 image（gogo image -h 看說明）

  gogo                                  內建 BusyBox 系統的 sh
  gogo -image alpine:3.22               alpine 的 sh
  gogo -image myapp.tar                 docker save 匯出的 image
  gogo -v C:\data:/data                 掛載主機資料夾（可讀寫）
  gogo -v C:\conf:/conf:ro -v a.txt:/root/a.txt -- ls -l /conf
  gogo -net                             對外連線全開（不含內網）
  gogo -allow github.com:443 -allow "*.alpinelinux.org"
  gogo -net -allow-private              連主機與內網也可以
  gogo -net -p 8080:80                  主機 127.0.0.1:8080 → VM 的 80
  gogo -v C:\src:/src -w /src -- ls     在 /src 底下執行
  gogo -v s3://bucket/data:/data        掛載 S3 bucket（或其中一個 prefix）
  gogo -s3-endpoint http://localhost:9000 -v s3://bucket:/mnt:ro
  gogo -- image                         執行 VM 裡名叫 image 的程式（不是子指令）

S3 認證依序讀取：AWS_ACCESS_KEY_ID／AWS_SECRET_ACCESS_KEY → MINIO_ACCESS_KEY／
MINIO_SECRET_KEY → ~/.aws/credentials。目前資料夾的 .env 會自動載入。
S3 是主機端存取：VM 不需要 -net，金鑰也不會進到 VM 裡。

旗標：
`

func main() {
	loadDotEnv(".env") // 要在定義旗標之前，旗標預設值才讀得到 .env 的內容
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "image" {
		os.Exit(runImage(args[1:]))
	}
	os.Exit(run(args))
}

func run(argv []string) int {
	ctx := context.Background()

	var (
		imageRef     string
		vols         volumes
		netAll       bool
		allows       hostRules
		denies       hostRules
		allowPrivate bool
		ports        publishes
	)
	fs := flag.NewFlagSet("gogo", flag.ContinueOnError)
	cacheDir := addCacheDirFlag(fs)
	fs.StringVar(&imageRef, "image", "", "image：registry 名稱、快取 ID、docker save 的 tar／資料夾，或 gogo image save 匯出的檔案；空白用內建 BusyBox。必須有 linux/arm64 版本")
	fs.Var(&vols, "v", "host:guest[:ro]，可重複。資料夾是即時掛載；檔案是開機時複製一份進去；host 寫 s3://bucket[/prefix] 掛載 S3")
	var s3opts s3Options
	fs.StringVar(&s3opts.endpoint, "s3-endpoint", os.Getenv("AWS_ENDPOINT_URL"), "S3 endpoint，例如 http://localhost:9000（環境變數 AWS_ENDPOINT_URL）；空白用 AWS")
	fs.StringVar(&s3opts.region, "s3-region", os.Getenv("AWS_REGION"), "S3 region（環境變數 AWS_REGION）")
	fs.DurationVar(&s3opts.flushDelay, "s3-flush-delay", 2*time.Second, "S3 檔案停止寫入多久之後上傳；gogo 正常結束時會立刻上傳剩下的")
	fs.BoolVar(&netAll, "net", false, "允許連到任何公網位址")
	fs.Var(&allows, "allow", "只允許這個目標，可重複：網域（*.example.com）、IP、CIDR，可加 :port[,port]")
	fs.Var(&denies, "deny", "封鎖這個目標（優先於 allow），格式同 -allow，可重複")
	fs.BoolVar(&allowPrivate, "allow-private", false, "讓 -net／-allow 也能連到 localhost 與內網位址（主機自己的網路）")
	workdir := fs.String("w", os.Getenv(workdirEnv), "VM 裡的工作目錄，要是絕對路徑（環境變數 "+workdirEnv+"）；空白用 image 的設定")
	fs.Var(&ports, "p", "[主機IP:]主機port:VM port[/udp]，可重複。沒寫主機IP 時只聽 127.0.0.1")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *workdir != "" && !path.IsAbs(*workdir) {
		fmt.Fprintf(os.Stderr, "-w 要是 VM 裡的絕對路徑：%q\n", *workdir)
		return 2
	}

	config := linux.Config{}
	if allowPrivate && !netAll && len(allows) == 0 {
		fmt.Fprintln(os.Stderr, "-allow-private 要搭配 -net 或 -allow")
		return 2
	}
	config.Network.Allow, config.Network.Deny = networkRules(netAll, allows, denies, allowPrivate)
	if imageRef != "" {
		image, closeImage, err := openImage(ctx, imageRef, oci.Options{CacheDir: *cacheDir})
		if err != nil {
			fmt.Fprintln(os.Stderr, "image:", err)
			return 1
		}
		defer closeImage() // defer 是後進先出，會在 vm.Close 之後才關
		config.Image = image
	}

	var files []volume
	for _, v := range vols {
		if strings.HasPrefix(v.host, "s3://") {
			bucket, err := newS3FS(ctx, v.host, s3opts)
			if err != nil {
				fmt.Fprintln(os.Stderr, "-v:", err)
				return 1
			}
			// 在 vm.Close 之後執行（defer 後進先出），VM 裡最後寫的檔案才不會遺失。
			defer func() {
				if err := bucket.Flush(); err != nil {
					fmt.Fprintf(os.Stderr, "gogo: 上傳到 %s 失敗，這些檔案沒有存進 bucket：%v\n", bucket, err)
				}
			}()
			config.Mounts = append(config.Mounts, linux.Mount{Path: v.guest, FS: bucket, ReadOnly: v.readOnly})
			fmt.Fprintf(os.Stderr, "gogo: %s -> VM %s\n", bucket, v.guest)
			continue
		}
		info, err := os.Stat(v.host)
		if err != nil {
			fmt.Fprintln(os.Stderr, "-v:", err)
			return 1
		}
		if !info.IsDir() {
			files = append(files, v)
			continue
		}
		dir, err := linux.OpenHostDir(v.host)
		if err != nil {
			fmt.Fprintln(os.Stderr, "-v:", err)
			return 1
		}
		defer dir.Close()
		config.Mounts = append(config.Mounts, linux.Mount{Path: v.guest, FS: dir, ReadOnly: v.readOnly})
	}

	vm, err := linux.New(config)
	if err != nil {
		fmt.Fprintln(os.Stderr, "boot:", err)
		return 1
	}
	defer vm.Close()

	for _, p := range ports {
		published, err := vm.Publish(p.network, p.host, p.guest)
		if err != nil {
			fmt.Fprintf(os.Stderr, "-p %s：%v\n", p.host, err)
			return 1
		}
		defer published.Close()
		fmt.Fprintf(os.Stderr, "gogo: %s %s -> VM %s\n", p.network, published.Addr(), p.guest)
	}

	for _, f := range files {
		if err := copyFile(ctx, vm, f.host, f.guest); err != nil {
			fmt.Fprintf(os.Stderr, "-v %s：複製檔案失敗：%v\n", f.host, err)
			return 1
		}
		if f.readOnly {
			fmt.Fprintf(os.Stderr, "gogo: %s 是複製進去的，:ro 不適用\n", f.host)
		}
	}

	args := fs.Args()
	if len(args) == 0 {
		args = []string{"sh"}
	}
	program := vm.Command(args[0], args[1:]...)
	program.Stdin, program.Stdout, program.Stderr = os.Stdin, os.Stdout, os.Stderr
	program.Dir = *workdir // 空字串 = 沿用 image 的 WorkingDir

	// 像 docker run -t：在 guest 的 terminal 上跑，提示字元、行編輯、
	// Ctrl+C 都由 guest 處理。
	stdin := int(os.Stdin.Fd())
	program.Terminal = &linux.Terminal{Term: os.Getenv("TERM")}
	interactive := term.IsTerminal(stdin)
	if interactive {
		if cols, rows, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
			program.Terminal.Rows, program.Terminal.Cols = rows, cols
		}
		// 本機的 terminal 原封不動把每個按鍵送過去（raw mode），
		// 按鍵的意義交給 guest 的 terminal 決定。
		if err := enableVTOutput(); err != nil {
			fmt.Fprintln(os.Stderr, "warning: enable VT output:", err)
		}
		state, err := term.MakeRaw(stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "raw terminal:", err)
			return 1
		}
		defer term.Restore(stdin, state) //nolint:errcheck // 結束前盡力還原
	}

	if err := program.Start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		return 1
	}

	done := make(chan struct{})
	if interactive {
		go followWindow(program, done)
	}
	err = program.Wait()
	close(done)

	var exit *linux.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	default:
		fmt.Fprintln(os.Stderr, "\r\nwait:", err)
		return 1
	}
}

// followWindow 讓 guest 的視窗大小跟著本機走。Windows 沒有 SIGWINCH，
// 所以用輪詢；Resize 失敗代表程式已經結束，交給 Wait 回報。
func followWindow(program *linux.Cmd, done <-chan struct{}) {
	fd := int(os.Stdout.Fd())
	lastCols, lastRows, _ := term.GetSize(fd)
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			cols, rows, err := term.GetSize(fd)
			if err != nil || (cols == lastCols && rows == lastRows) {
				continue
			}
			lastCols, lastRows = cols, rows
			_ = program.Resize(rows, cols)
		}
	}
}
