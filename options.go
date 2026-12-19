package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	linux "github.com/goccy/go-linux"
	"github.com/goccy/go-linux/oci"
)

// volume 是一個 -v host:guest[:ro|:rw]。
type volume struct {
	host     string
	guest    string
	readOnly bool
}

// volumes 讓 -v 可以重複給。
type volumes []volume

func (v *volumes) String() string { return fmt.Sprint(*v) }

func (v *volumes) Set(s string) error {
	vol, err := parseVolume(s)
	if err != nil {
		return err
	}
	*v = append(*v, vol)
	return nil
}

// parseVolume 解析 host:guest[:ro|:rw]。Windows 路徑本身帶冒號（C:\data），
// 所以用「guest 一定是 / 開頭」來切：找最後一個 ":/"。
func parseVolume(s string) (volume, error) {
	var vol volume
	switch {
	case strings.HasSuffix(s, ":ro"):
		vol.readOnly = true
		s = strings.TrimSuffix(s, ":ro")
	case strings.HasSuffix(s, ":rw"):
		s = strings.TrimSuffix(s, ":rw")
	}
	if rest, ok := strings.CutPrefix(s, "s3://"); ok {
		// s3://bucket[/prefix]:/guest —— bucket 與 prefix 裡不會有 ":/"
		i := strings.Index(rest, ":/")
		if i <= 0 {
			return vol, fmt.Errorf("-v %q：格式是 s3://bucket[/prefix]:/guest[:ro]", s)
		}
		vol.host, vol.guest = "s3://"+rest[:i], path.Clean(rest[i+1:])
		return vol, nil
	}
	i := strings.LastIndex(s, ":/")
	if i <= 0 {
		return vol, fmt.Errorf("-v %q：格式是 host:guest[:ro]，guest 要是 / 開頭的絕對路徑", s)
	}
	vol.host, vol.guest = s[:i], path.Clean(s[i+1:])
	if vol.guest == "/" {
		return vol, fmt.Errorf("-v %q：不能掛在 /", s)
	}
	return vol, nil
}

// openImage 依 ref 取得 image，回傳的 closer 要在 VM 關掉之後才呼叫：
//   - 存在的檔案／資料夾：先當 docker save 的輸出載入，不是的話再當
//     gogo image save 匯出的檔案讀（不經快取）
//   - 快取裡的 ID（可只寫開頭）：直接開啟
//   - 其他：從 registry 拉，連不上時退回快取
func openImage(ctx context.Context, ref string, opts oci.Options) (*oci.Image, func(), error) {
	if _, err := os.Stat(ref); err == nil {
		fmt.Fprintf(os.Stderr, "gogo: 載入 %s\n", ref)
		img, loadErr := oci.Load(ref, opts)
		if loadErr == nil {
			return img, func() { _ = img.Close() }, nil
		}
		f, err := os.Open(ref)
		if err != nil {
			return nil, nil, err
		}
		img, readErr := oci.Read(f)
		if readErr != nil {
			_ = f.Close()
			return nil, nil, errors.Join(loadErr, readErr)
		}
		return img, func() { _ = f.Close() }, nil
	}
	if _, err := oci.FindReference(ref, opts); err != nil {
		if _, err := oci.Find(ref, opts); err == nil { // 是 ID，不是名稱
			img, err := oci.Open(ref, opts)
			if err != nil {
				return nil, nil, err
			}
			return img, func() { _ = img.Close() }, nil
		}
	}
	fmt.Fprintf(os.Stderr, "gogo: 拉取 %s（第一次會比較久）\n", ref)
	img, pullErr := oci.Pull(ctx, ref, opts)
	if pullErr == nil {
		return img, func() { _ = img.Close() }, nil
	}
	img, err := oci.Open(ref, opts)
	if err != nil {
		return nil, nil, errors.Join(pullErr, err)
	}
	fmt.Fprintf(os.Stderr, "gogo: 無法連到 registry，改用快取：%v\n", pullErr)
	return img, func() { _ = img.Close() }, nil
}

// copyFile 把主機的單一檔案複製到 VM 的 guest 路徑（開機時一次性複製，
// 之後兩邊不同步）。Mount 只能掛資料夾，所以單一檔案走這條路。
func copyFile(ctx context.Context, vm *linux.Machine, host, guest string) error {
	data, err := os.ReadFile(host)
	if err != nil {
		return err
	}
	info, err := os.Stat(host)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name:    path.Base(guest),
		Mode:    int64(info.Mode().Perm()),
		Size:    int64(len(data)),
		ModTime: info.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return vm.CopyTo(ctx, path.Dir(guest), io.Reader(&buf))
}
