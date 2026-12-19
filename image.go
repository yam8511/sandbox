package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/goccy/go-linux/oci"
)

const cacheDirEnv = "GOGO_CACHE_DIR"

const imageUsage = `用法：gogo image [-cache-dir 路徑] <子指令> [參數]

子指令：
  ls                     列出快取裡的 image
  pull <名稱>...         從 registry 拉取（必須有 linux/arm64 版本）
  rm <名稱|ID>...        刪除；給名稱只刪該名稱，給 ID（可只寫開頭）連同所有名稱一起刪
  inspect <名稱|ID>      顯示 image 的設定（Entrypoint、Env、Ports…）
  prune                  刪除沒有任何名稱指向的 image（被新版取代的舊版、load 進來的）
  load <tar|資料夾>      匯入 docker save／podman save 的輸出
  save <名稱|ID> <檔案>  匯出轉換好的 image 檔，之後可用 -image <檔案> 直接開機

快取位置：-cache-dir ＞ 環境變數 ` + cacheDirEnv + ` ＞ 預設（%LocalAppData%\go-linux\images）

旗標：
`

// addCacheDirFlag 讓主指令與 image 子指令共用同一個旗標定義。
func addCacheDirFlag(fs *flag.FlagSet) *string {
	return fs.String("cache-dir", os.Getenv(cacheDirEnv),
		"image 快取資料夾（環境變數 "+cacheDirEnv+"）；空白用預設位置")
}

// defaultCacheDir 是 go-linux 在沒給 CacheDir 時用的位置，只用來顯示。
func defaultCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "（無法取得使用者快取資料夾）"
	}
	return filepath.Join(dir, "go-linux", "images")
}

func runImage(args []string) int {
	fs := flag.NewFlagSet("gogo image", flag.ContinueOnError)
	cacheDir := addCacheDirFlag(fs)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, imageUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	opts := oci.Options{CacheDir: *cacheDir}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}
	cmd, params := rest[0], rest[1:]

	var err error
	switch cmd {
	case "ls", "list":
		err = imageList(opts)
	case "pull":
		err = eachArg(params, "pull <名稱>...", func(ref string) error { return imagePull(ref, opts) })
	case "rm", "remove":
		err = eachArg(params, "rm <名稱|ID>...", func(name string) error { return imageRemove(name, opts) })
	case "inspect":
		if len(params) != 1 {
			err = usageErr("inspect <名稱|ID>")
			break
		}
		err = imageInspect(params[0], opts)
	case "prune":
		err = imagePrune(opts)
	case "load":
		err = eachArg(params, "load <tar|資料夾>...", func(p string) error { return imageLoad(p, opts) })
	case "save":
		if len(params) != 2 {
			err = usageErr("save <名稱|ID> <檔案>")
			break
		}
		err = imageSave(params[0], params[1], opts)
	default:
		fmt.Fprintf(os.Stderr, "不認識的子指令 %q\n\n", cmd)
		fs.Usage()
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gogo image "+cmd+":", err)
		if _, ok := errors.AsType[usageError](err); ok {
			return 2
		}
		return 1
	}
	return 0
}

type usageError string

func (u usageError) Error() string { return "用法：gogo image " + string(u) }

func usageErr(s string) error { return usageError(s) }

// eachArg 對每個參數執行 fn，全部跑完再回報；一個失敗不擋住後面的。
func eachArg(params []string, usage string, fn func(string) error) error {
	if len(params) == 0 {
		return usageErr(usage)
	}
	var errs []error
	for _, p := range params {
		if err := fn(p); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", p, err))
		}
	}
	return errors.Join(errs...)
}

func imageList(opts oci.Options) error {
	images, err := oci.List(opts)
	if err != nil {
		return err
	}
	dir := opts.CacheDir
	if dir == "" {
		dir = defaultCacheDir()
	}
	fmt.Fprintln(os.Stderr, "快取位置：", dir)
	// 清單是指令輸出，走 stdout（可以 | grep）。
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSIZE\tCONVERTED\tREFERENCES")
	var total int64
	for _, img := range images {
		refs := strings.Join(img.References, ", ")
		if refs == "" {
			refs = "<none>"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", shortID(img.ID), humanSize(img.Size), img.Converted.Local().Format(time.DateTime), refs)
		total += img.Size
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "共 %d 個，%s\n", len(images), humanSize(total))
	return nil
}

func imagePull(ref string, opts oci.Options) error {
	fmt.Fprintf(os.Stderr, "拉取 %s…\n", ref)
	img, err := oci.Pull(context.Background(), ref, opts)
	if err != nil {
		return err
	}
	if err := img.Close(); err != nil {
		return err
	}
	return printCached(ref, opts)
}

func imageRemove(name string, opts oci.Options) error {
	c, err := oci.Find(name, opts)
	if err != nil {
		return err
	}
	if err := oci.Remove(name, opts); err != nil {
		return err
	}
	fmt.Printf("已刪除 %s（%s）\n", name, shortID(c.ID))
	return nil
}

func imageInspect(name string, opts oci.Options) error {
	c, err := oci.Find(name, opts)
	if err != nil {
		return err
	}
	img, err := oci.Open(name, opts)
	if err != nil {
		return err
	}
	defer img.Close()
	out := struct {
		ID         string    `json:"id"`
		References []string  `json:"references"`
		Size       int64     `json:"size"`
		Converted  time.Time `json:"converted"`
		Config     any       `json:"config"`
	}{c.ID, c.References, c.Size, c.Converted, img.Config()}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func imagePrune(opts oci.Options) error {
	images, err := oci.List(opts)
	if err != nil {
		return err
	}
	var freed int64
	var n int
	var errs []error
	for _, img := range images {
		if len(img.References) > 0 {
			continue
		}
		if err := oci.Remove(img.ID, opts); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", shortID(img.ID), err))
			continue
		}
		fmt.Printf("已刪除 %s\n", shortID(img.ID))
		freed += img.Size
		n++
	}
	fmt.Fprintf(os.Stderr, "刪除 %d 個，釋放 %s\n", n, humanSize(freed))
	return errors.Join(errs...)
}

func imageLoad(p string, opts oci.Options) error {
	fmt.Fprintf(os.Stderr, "匯入 %s…\n", p)
	img, err := oci.Load(p, opts)
	if err != nil {
		return err
	}
	cfg := img.Config()
	if err := img.Close(); err != nil {
		return err
	}
	fmt.Printf("已匯入 %s（entrypoint %v，cmd %v）\n", p, cfg.Entrypoint, cfg.Cmd)
	fmt.Fprintln(os.Stderr, "load 進來的 image 沒有名稱：用 gogo image ls 查 ID，再以 -image <ID> 或 -image <tar> 使用")
	return nil
}

func imageSave(name, file string, opts oci.Options) error {
	img, err := oci.Open(name, opts)
	if err != nil {
		return err
	}
	defer img.Close()
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	n, err := img.WriteTo(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(file) // 寫到一半的檔案留著只會誤導
		return err
	}
	fmt.Printf("已匯出 %s → %s（%s）\n", name, file, humanSize(n))
	return nil
}

func printCached(name string, opts oci.Options) error {
	c, err := oci.Find(name, opts)
	if err != nil {
		return err
	}
	fmt.Printf("%s  %s  %s\n", shortID(c.ID), humanSize(c.Size), strings.Join(c.References, ", "))
	return nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
