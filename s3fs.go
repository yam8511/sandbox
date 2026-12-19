package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// s3Options 是所有 s3:// 掛載共用的連線設定。
type s3Options struct {
	endpoint   string        // http(s)://host[:port]；空白 = AWS
	region     string        //
	flushDelay time.Duration // 檔案停止寫入多久之後才上傳
}

// s3FS 把一個 bucket（或其中一個 prefix）變成 go-linux Mount 用的 io/fs.FS。
//
// 目錄的表示法和 s3fs／mountpoint-s3／csi-s3 一樣：key 以 "/" 分層，
// 空目錄用一個以 "/" 結尾的 0 byte 物件標記。
//
// ⚠️ go-linux 每一次 write() 都會用「整個檔案」呼叫 WriteFile。直接 PUT 的話，
// 用 64 KiB 寫完一個 10 MiB 的檔案要上傳 160 次、總共約 800 MiB。所以 WriteFile
// 只把內容放進 pending，檔案停止寫入 flushDelay 之後才上傳一次；讀取路徑
// （Open／Stat／ReadDir）會先看 pending，VM 裡立刻讀得到自己剛寫的東西。
// 代價是 gogo 被強制結束時，最後 flushDelay 內寫的檔案會遺失（正常結束會 Flush）。
type s3FS struct {
	client     *minio.Client
	bucket     string
	prefix     string // "" 或以 "/" 結尾
	flushDelay time.Duration
	mounted    time.Time // 目錄沒有修改時間，用掛載時間代替

	mu      sync.Mutex
	pending map[string]*pendingFile
	gen     uint64

	// uploadMu 讓所有會改動 bucket 的操作排隊。少了它，同一個檔案的兩次上傳
	// 可能後發先至（舊內容蓋掉新內容），刪除也可能被進行中的上傳復活。
	uploadMu sync.Mutex
}

type pendingFile struct {
	data  []byte
	perm  fs.FileMode
	mod   time.Time
	gen   uint64
	timer *time.Timer
}

// newS3FS 解析 s3://bucket[/prefix] 並確認 bucket 存在（像 CSI 一樣，
// 掛載當下就失敗，而不是等 VM 裡第一次讀檔才冒出 I/O error）。
func newS3FS(ctx context.Context, rawURL string, opts s3Options) (*s3FS, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "s3" || u.Host == "" {
		return nil, fmt.Errorf("%q 不是 s3://bucket[/prefix]", rawURL)
	}
	prefix := strings.Trim(u.Path, "/")
	if prefix != "" {
		prefix += "/"
	}

	endpoint := opts.endpoint
	if endpoint == "" {
		endpoint = "https://s3.amazonaws.com"
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	eu, err := url.Parse(endpoint)
	if err != nil || eu.Host == "" {
		return nil, fmt.Errorf("S3 endpoint %q 不合法", opts.endpoint)
	}

	// 和 AWS CLI 相同的來源順序：環境變數 → MinIO 的環境變數 → ~/.aws/credentials。
	creds := credentials.NewChainCredentials([]credentials.Provider{
		&credentials.EnvAWS{},
		&credentials.EnvMinio{},
		&credentials.FileAWSCredentials{},
	})
	client, err := minio.New(eu.Host, &minio.Options{
		Creds:  creds,
		Secure: eu.Scheme == "https",
		Region: opts.region,
		// Auto：AWS 用 virtual-host，其他（MinIO、rustfs…）用 path-style。
		BucketLookup: minio.BucketLookupAuto,
	})
	if err != nil {
		return nil, err
	}

	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ok, err := client.BucketExists(checkCtx, u.Host)
	if err != nil {
		return nil, fmt.Errorf("連不到 bucket %s（%s）：%w", u.Host, eu.Host, err)
	}
	if !ok {
		return nil, fmt.Errorf("bucket %s 不存在（%s）", u.Host, eu.Host)
	}

	delay := opts.flushDelay
	if delay <= 0 {
		delay = 2 * time.Second
	}
	return &s3FS{
		client:     client,
		bucket:     u.Host,
		prefix:     prefix,
		flushDelay: delay,
		mounted:    time.Now(),
		pending:    map[string]*pendingFile{},
	}, nil
}

func (s *s3FS) String() string { return "s3://" + s.bucket + "/" + s.prefix }

// logf 在 raw mode 的終端機上也排得整齊（每行自己回到行首）。
func (s *s3FS) logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "\r\ngogo %s: %s\r\n", s, fmt.Sprintf(format, args...))
}

func (s *s3FS) key(name string) string {
	if name == "." {
		return s.prefix
	}
	return s.prefix + name
}

// dirKey 是列出某個目錄內容時用的 prefix。
func (s *s3FS) dirKey(name string) string {
	if name == "." {
		return s.prefix
	}
	return s.prefix + name + "/"
}

func notFound(err error) bool {
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NotFound", "NoSuchObject":
		return true
	}
	return false
}

// ioErr 把 S3 的錯誤轉成 VM 看得懂的 EIO，並留下紀錄
// （VM 裡只會看到 "I/O error"，真正的原因只在這裡）。
func (s *s3FS) ioErr(op, name string, err error) error {
	s.logf("%s %s：%v", op, name, err)
	return &fs.PathError{Op: op, Path: name, Err: syscall.EIO}
}

// ---- 讀取 ----

type s3Info struct {
	name string
	size int64
	mod  time.Time
	dir  bool
}

func (i *s3Info) Name() string       { return i.name }
func (i *s3Info) Size() int64        { return i.size }
func (i *s3Info) ModTime() time.Time { return i.mod }
func (i *s3Info) IsDir() bool        { return i.dir }
func (i *s3Info) Sys() any           { return nil }
func (i *s3Info) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

func (i *s3Info) Type() fs.FileMode          { return i.Mode().Type() }
func (i *s3Info) Info() (fs.FileInfo, error) { return i, nil }

func (s *s3FS) Stat(name string) (fs.FileInfo, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
	}
	if name == "." {
		return &s3Info{name: ".", mod: s.mounted, dir: true}, nil
	}
	s.mu.Lock()
	if p := s.pending[name]; p != nil {
		info := &s3Info{name: path.Base(name), size: int64(len(p.data)), mod: p.mod}
		s.mu.Unlock()
		return info, nil
	}
	s.mu.Unlock()

	ctx := context.Background()
	obj, err := s.client.StatObject(ctx, s.bucket, s.key(name), minio.StatObjectOptions{})
	if err == nil {
		return &s3Info{name: path.Base(name), size: obj.Size, mod: obj.LastModified}, nil
	}
	if !notFound(err) {
		return nil, s.ioErr("stat", name, err)
	}
	// 不是檔案：底下有任何東西（含目錄標記）就是目錄。
	isDir, err := s.hasAny(ctx, s.dirKey(name), "")
	if err != nil {
		return nil, s.ioErr("stat", name, err)
	}
	if !isDir && !s.pendingUnder(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return &s3Info{name: path.Base(name), mod: s.mounted, dir: true}, nil
}

// hasAny 回報 prefix 底下有沒有 skip 以外的物件。
func (s *s3FS) hasAny(ctx context.Context, prefix, skip string) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // 提早離開時停掉 ListObjects 的 goroutine
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return false, obj.Err
		}
		if obj.Key != skip {
			return true, nil
		}
	}
	return false, nil
}

func (s *s3FS) pendingUnder(dir string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.pending {
		if strings.HasPrefix(name, dir+"/") {
			return true
		}
	}
	return false
}

func (s *s3FS) ReadDir(name string) ([]fs.DirEntry, error) {
	info, err := s.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: syscall.ENOTDIR}
	}
	prefix := s.dirKey(name)
	seen := map[string]fs.DirEntry{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix}) {
		if obj.Err != nil {
			return nil, s.ioErr("readdir", name, obj.Err)
		}
		rest := strings.TrimPrefix(obj.Key, prefix)
		switch {
		case rest == "": // 這個目錄自己的標記
		case strings.HasSuffix(rest, "/"):
			n := strings.TrimSuffix(rest, "/")
			seen[n] = &s3Info{name: n, mod: s.mounted, dir: true}
		default:
			seen[rest] = &s3Info{name: rest, size: obj.Size, mod: obj.LastModified}
		}
	}
	// 還沒上傳的檔案也要列出來，並以 pending 的大小為準。
	s.mu.Lock()
	for pname, p := range s.pending {
		var rel string
		if name == "." {
			rel = pname
		} else if r, ok := strings.CutPrefix(pname, name+"/"); ok {
			rel = r
		} else {
			continue
		}
		if first, _, nested := strings.Cut(rel, "/"); nested {
			if _, ok := seen[first]; !ok {
				seen[first] = &s3Info{name: first, mod: s.mounted, dir: true}
			}
			continue
		}
		seen[rel] = &s3Info{name: rel, size: int64(len(p.data)), mod: p.mod}
	}
	s.mu.Unlock()

	entries := make([]fs.DirEntry, 0, len(seen))
	for _, e := range seen {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

func (s *s3FS) Open(name string) (fs.File, error) {
	info, err := s.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return &s3Dir{fs: s, name: name, info: info}, nil
	}
	s.mu.Lock()
	if p := s.pending[name]; p != nil {
		f := &memFile{Reader: bytes.NewReader(slices.Clone(p.data)), info: info}
		s.mu.Unlock()
		return f, nil
	}
	s.mu.Unlock()
	obj, err := s.client.GetObject(context.Background(), s.bucket, s.key(name), minio.GetObjectOptions{})
	if err != nil {
		return nil, s.ioErr("open", name, err)
	}
	return &s3File{Object: obj, info: info}, nil
}

// s3File 是 bucket 裡的一個物件。minio.Object 本身就有 Read／ReadAt／Seek，
// 依需要以 Range GET 讀取，不會整個下載；這裡只換掉 Stat 的型別。
type s3File struct {
	*minio.Object
	info fs.FileInfo
}

func (f *s3File) Stat() (fs.FileInfo, error) { return f.info, nil }

type memFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *memFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *memFile) Close() error               { return nil }

type s3Dir struct {
	fs      *s3FS
	name    string
	info    fs.FileInfo
	entries []fs.DirEntry
	loaded  bool
}

func (d *s3Dir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *s3Dir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.name, Err: syscall.EISDIR}
}
func (d *s3Dir) Close() error { return nil }

func (d *s3Dir) ReadDir(n int) ([]fs.DirEntry, error) {
	if !d.loaded {
		entries, err := d.fs.ReadDir(d.name)
		if err != nil {
			return nil, err
		}
		d.entries, d.loaded = entries, true
	}
	if n <= 0 {
		out := d.entries
		d.entries = nil
		return out, nil
	}
	if len(d.entries) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(d.entries))
	out := d.entries[:n]
	d.entries = d.entries[n:]
	return out, nil
}

// ---- 寫入（go-linux 依方法簽名找到這些） ----

func (s *s3FS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	if !fs.ValidPath(name) || name == "." {
		return &fs.PathError{Op: "write", Path: name, Err: fs.ErrInvalid}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPending(name, slices.Clone(data), perm) // data 是 go-linux 的緩衝區，之後會被改
	return nil
}

// setPending 放進（或更新）待上傳的內容，並重新計時。s.mu 已鎖。
func (s *s3FS) setPending(name string, data []byte, perm fs.FileMode) {
	p := s.pending[name]
	if p == nil {
		p = &pendingFile{}
		s.pending[name] = p
	} else if p.timer != nil {
		p.timer.Stop()
	}
	s.gen++
	p.data, p.perm, p.mod, p.gen = data, perm, time.Now(), s.gen
	gen := p.gen
	p.timer = time.AfterFunc(s.flushDelay, func() { s.flushOne(name, gen) })
}

// dropPending 丟掉待上傳的內容，回報原本有沒有。s.mu 已鎖。
func (s *s3FS) dropPending(name string) (*pendingFile, bool) {
	p := s.pending[name]
	if p == nil {
		return nil, false
	}
	if p.timer != nil {
		p.timer.Stop()
	}
	delete(s.pending, name)
	return p, true
}

// flushOne 上傳一個檔案；gen 不同代表計時後又被寫過，交給下一次計時。
func (s *s3FS) flushOne(name string, gen uint64) {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if err := s.upload(name, gen); err != nil {
		s.logf("上傳 %s 失敗，5 秒後重試：%v", name, err)
		s.mu.Lock()
		if p := s.pending[name]; p != nil && p.gen == gen {
			p.timer = time.AfterFunc(5*time.Second, func() { s.flushOne(name, gen) })
		}
		s.mu.Unlock()
	}
}

// upload 在持有 uploadMu 時呼叫。gen 為 0 表示不論版本都上傳（Flush 用）。
func (s *s3FS) upload(name string, gen uint64) error {
	s.mu.Lock()
	p := s.pending[name]
	if p == nil || (gen != 0 && p.gen != gen) {
		s.mu.Unlock()
		return nil
	}
	data, cur := p.data, p.gen
	s.mu.Unlock()

	_, err := s.client.PutObject(context.Background(), s.bucket, s.key(name),
		bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if p := s.pending[name]; p != nil && p.gen == cur {
		p.timer.Stop()
		delete(s.pending, name)
	}
	s.mu.Unlock()
	return nil
}

// Flush 立刻上傳所有還沒上傳的檔案。正常結束前一定要呼叫。
func (s *s3FS) Flush() error {
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	s.mu.Lock()
	names := make([]string, 0, len(s.pending))
	for name, p := range s.pending {
		p.timer.Stop()
		names = append(names, name)
	}
	s.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	fmt.Fprintf(os.Stderr, "gogo: 上傳 %d 個檔案到 %s…\n", len(names), s)
	var errs []error
	for _, name := range names {
		if err := s.upload(name, 0); err != nil {
			errs = append(errs, fmt.Errorf("%s：%w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *s3FS) Mkdir(name string, perm fs.FileMode) error {
	if _, err := s.Stat(name); err == nil {
		return &fs.PathError{Op: "mkdir", Path: name, Err: fs.ErrExist}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	_, err := s.client.PutObject(context.Background(), s.bucket, s.dirKey(name),
		bytes.NewReader(nil), 0, minio.PutObjectOptions{})
	if err != nil {
		return s.ioErr("mkdir", name, err)
	}
	return nil
}

func (s *s3FS) Remove(name string) error {
	info, err := s.Stat(name)
	if err != nil {
		return err
	}
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	ctx := context.Background()
	if info.IsDir() {
		if s.pendingUnder(name) {
			return &fs.PathError{Op: "remove", Path: name, Err: syscall.ENOTEMPTY}
		}
		marker := s.dirKey(name)
		nonEmpty, err := s.hasAny(ctx, marker, marker)
		if err != nil {
			return s.ioErr("remove", name, err)
		}
		if nonEmpty {
			return &fs.PathError{Op: "remove", Path: name, Err: syscall.ENOTEMPTY}
		}
		if err := s.client.RemoveObject(ctx, s.bucket, marker, minio.RemoveObjectOptions{}); err != nil {
			return s.ioErr("remove", name, err)
		}
		return nil
	}
	s.mu.Lock()
	s.dropPending(name)
	s.mu.Unlock()
	// 只存在於 pending 的檔案在 bucket 裡沒有物件；S3 刪除不存在的 key 也算成功。
	if err := s.client.RemoveObject(ctx, s.bucket, s.key(name), minio.RemoveObjectOptions{}); err != nil {
		return s.ioErr("remove", name, err)
	}
	return nil
}

// Rename：S3 沒有改名，只能複製再刪除，所以目錄改名的成本與裡面的物件數成正比。
func (s *s3FS) Rename(oldName, newName string) error {
	info, err := s.Stat(oldName)
	if err != nil {
		return err
	}
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	ctx := context.Background()

	// 先把 pending 的內容搬到新名字（含目錄底下的）。
	moved := map[string]bool{}
	s.mu.Lock()
	for name := range s.pending {
		var to string
		switch {
		case name == oldName:
			to = newName
		case info.IsDir() && strings.HasPrefix(name, oldName+"/"):
			to = newName + name[len(oldName):]
		default:
			continue
		}
		p, _ := s.dropPending(name)
		s.setPending(to, p.data, p.perm)
		moved[name] = true
	}
	s.mu.Unlock()

	move := func(from, to string, copyIt bool) error {
		if copyIt {
			_, err := s.client.CopyObject(ctx,
				minio.CopyDestOptions{Bucket: s.bucket, Object: to},
				minio.CopySrcOptions{Bucket: s.bucket, Object: from})
			if err != nil && !notFound(err) {
				return err
			}
		}
		return s.client.RemoveObject(ctx, s.bucket, from, minio.RemoveObjectOptions{})
	}

	if !info.IsDir() {
		// pending 搬過去的話 bucket 裡的舊內容已經過時，只刪不複製。
		if err := move(s.key(oldName), s.key(newName), !moved[oldName]); err != nil {
			return s.ioErr("rename", oldName, err)
		}
		return nil
	}
	from := s.dirKey(oldName)
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for obj := range s.client.ListObjects(lctx, s.bucket, minio.ListObjectsOptions{Prefix: from, Recursive: true}) {
		if obj.Err != nil {
			return s.ioErr("rename", oldName, obj.Err)
		}
		rel := strings.TrimPrefix(obj.Key, s.prefix)
		stale := moved[rel]
		if err := move(obj.Key, s.dirKey(newName)+strings.TrimPrefix(obj.Key, from), !stale); err != nil {
			return s.ioErr("rename", oldName, err)
		}
	}
	return nil
}
