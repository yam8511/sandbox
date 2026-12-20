# gogo

在 Go 程式裡開一台 Linux VM，直接進入互動式終端機。底層用的是
[`github.com/goccy/go-linux`](https://github.com/goccy/go-linux)：Linux 核心跑在 gogo 的進程裡，
不需要 Docker、WSL、Hyper-V 或系統管理員權限。

```
gogo                                  # 內建 BusyBox 的 sh
gogo -image alpine:3.22               # 用 alpine 開機
gogo -v C:\data:/data -net -p 8080:80 # 掛載資料夾、開網路、轉發埠
```

## 功能一覽

| 功能 | 旗標 | 說明 |
|---|---|---|
| 互動式終端機 | （預設） | 有 raw mode、會跟著視窗調整大小、會傳回 VM 內程式的結束碼 |
| 工作目錄 | `-w` | 程式在 VM 裡的哪個目錄執行 |
| 選擇 image | `-image` | registry 名稱、快取 ID、`docker save` 的 tar，或 `gogo image save` 匯出的檔案 |
| 掛載主機資料夾／檔案 | `-v host:guest[:ro]` | 資料夾即時掛載，單一檔案在開機時複製進去 |
| 掛載 S3 bucket | `-v s3://bucket[/prefix]:guest[:ro]` | 類似 CSI 的 S3 掛載，AWS／MinIO／rustfs 都可以 |
| 對外網路 | `-net`、`-allow`、`-deny`、`-allow-private` | 預設完全不能連線，要明確打開 |
| 埠轉發 | `-p [hostIP:]hostPort:guestPort[/udp]` | 主機連到 VM 裡的服務 |
| image 管理 | `gogo image <子指令>` | ls／pull／rm／inspect／prune／load／save |

## 建置

需要 Go 1.27 以上。

```
go build -o gogo.exe .
```

## 使用方式

```
gogo [旗標] [程式 [參數...]]
gogo image <子指令>
```

沒給程式時執行 `sh`。給了程式就在 VM 裡執行它，結束後 gogo 用它的結束碼退出：

```
gogo -- uname -a
gogo -image alpine:3.22 -- cat /etc/os-release
gogo -- image          # 執行 VM 裡名叫 image 的程式（不是子指令）
```

### 工作目錄

```
gogo -w /tmp                                # 在 /tmp 開 sh
gogo -v C:\src:/src -w /src -- ls           # 搭配掛載，在專案資料夾裡執行
```

- `-w` 要是 VM 裡的絕對路徑，相對路徑會被當成用法錯誤（結束碼 2）。
- 目錄不存在時無法啟動（結束碼 1）。
- 沒給時用 image 設定的 WorkingDir；內建 BusyBox 是 `/root`。

### 選擇 image

```
gogo -image alpine:3.22        # 從 registry 拉取（連不上時用快取）
gogo -image 3f2a9c             # 用快取 ID（可只寫開頭）
gogo -image myapp.tar          # docker save／podman save 的輸出
gogo -image alpine.img         # gogo image save 匯出的檔案
```

不給 `-image` 時用 go-linux 內建的 BusyBox 系統。

### 掛載

```
gogo -v C:\data:/data                       # 讀寫
gogo -v C:\conf:/conf:ro                    # 唯讀
gogo -v .\a.txt:/root/a.txt                 # 單一檔案（開機時複製）
```

- `-v` 可以重複。
- Windows 路徑（`C:\x`）可以直接寫，gogo 會從最後一個 `:/` 切開主機與 VM 路徑。
- 主機資料夾裡的檔案在 VM 裡一律顯示為 0777。
- 單一檔案是複製進去的，VM 裡改了不會寫回主機，也不適用 `:ro`。

### 掛載 S3 bucket

```
gogo -v s3://my-bucket:/mnt
gogo -v s3://my-bucket/data:/data:ro
gogo -s3-endpoint http://localhost:9000 -v s3://bucket:/mnt
```

- 由主機端存取 S3：VM 不需要 `-net`，金鑰也不會進到 VM 裡。
- 認證依序讀取：`AWS_ACCESS_KEY_ID`／`AWS_SECRET_ACCESS_KEY` →
  `MINIO_ACCESS_KEY`／`MINIO_SECRET_KEY` → `~/.aws/credentials`。
- 開機前會先確認 bucket 存在、金鑰正確，有問題會直接報錯退出。
- 寫入的檔案會在停止寫入 `-s3-flush-delay`（預設 2 秒）之後上傳。gogo 正常結束時，還沒上傳的會立刻上傳；上傳失敗會列出沒存進去的檔案。
- 支援讀檔、列目錄、寫檔、`mkdir`（建立 `name/` 標記物件）、`rm`、`rmdir`（非空目錄會失敗）、`mv`。

S3 的限制：

- S3 沒有真正的目錄。目錄裡最後一個檔案刪掉後，沒有用 `mkdir` 建立的目錄也會跟著消失。
- 寫檔是整個物件重新上傳。go-linux 對每個掛載點有 256 MiB 的寫入緩衝上限。
- 不支援 symlink、hard link、chmod。
- 被強制結束（例如直接關掉視窗）時，還在等待上傳的檔案會遺失。

### 網路

VM 預設完全不能連線，連 DNS 都不行。

```
gogo -net                                    # 公網全開（不含內網與主機）
gogo -allow github.com:443 -allow "*.alpinelinux.org"
gogo -allow 10.0.0.0/8:22,80                 # IP／CIDR，可指定埠
gogo -net -deny example.com                  # 全開但封鎖某個目標（deny 優先）
gogo -net -allow-private                     # 也能連 localhost 與內網
gogo -net -p 8080:80                         # 主機 127.0.0.1:8080 → VM 的 80
gogo -p 0.0.0.0:5353:53/udp                  # UDP，綁定所有介面
```

- `-allow-private` 要搭配 `-net` 或 `-allow` 才有意義。
- VM 裡的 `127.0.0.1` 是 VM 自己。要連主機上的服務，請用主機的區網 IP 並加上 `-allow-private`（沒有 host-gateway 位址）。
- `-p` 的主機 IP 預設為 `127.0.0.1`，啟動時會印出實際綁定的位址。

### 管理 image

```
gogo image ls                       # 列出快取（表格在 stdout，位置與總量在 stderr）
gogo image pull alpine:3.22 debian:bookworm
gogo image inspect alpine:3.22      # JSON：Entrypoint、Env、Ports…
gogo image rm alpine:3.22           # 給名稱只刪該名稱；給 ID 連同所有名稱一起刪
gogo image prune                    # 刪掉沒有任何名稱指向的 image
gogo image load myapp.tar           # 匯入 docker save／podman save 的輸出
gogo image save alpine:3.22 a.img   # 匯出轉換好的 image，之後可用 -image a.img 開機
```

結束碼：成功 0、執行失敗 1、用法錯誤 2。

## 設定

每個旗標都可以用環境變數設定，旗標優先。gogo 啟動時會自動載入目前資料夾的 `.env`，
已經設定的環境變數不會被 `.env` 蓋掉。可設定的變數見 [`env.example`](env.example)：

| 環境變數 | 對應旗標 | 說明 |
|---|---|---|
| `GOGO_CACHE_DIR` | `-cache-dir` | image 快取資料夾，預設 `%LocalAppData%\go-linux\images` |
| `GOGO_WORKDIR` | `-w` | VM 裡的工作目錄（絕對路徑） |
| `AWS_ENDPOINT_URL` | `-s3-endpoint` | S3 endpoint，空白用 AWS |
| `AWS_REGION` | `-s3-region` | S3 region |
| `AWS_ACCESS_KEY_ID`／`AWS_SECRET_ACCESS_KEY` | — | S3 金鑰 |

`.env` 已列在 `.gitignore`，不會被 commit。

## 已知限制

- **只能跑 linux/arm64**：VM 的 CPU 一律是模擬的 arm64，不能指定 linux/amd64。image 必須有 arm64 版本。
- **Windows 主機上 VM 記憶體沒有防護**（go-linux 的限制）。
- Windows 沒有 SIGWINCH，視窗大小是每 300ms 輪詢一次。
- 不是在終端機裡執行時（例如 stdin 是 pipe），不會切換到 raw mode，輸出裡可能出現 `ESC[6n` 之類的控制碼。

## 檔案結構

| 檔案 | 內容 |
|---|---|
| `main.go` | 主指令：旗標解析、開機、終端機、等待結束 |
| `options.go` | `-v` 解析、開啟 image、複製單一檔案 |
| `network.go` | `-allow`／`-deny`／`-p` 的解析與網路規則 |
| `s3fs.go` | S3 掛載（實作 go-linux 的 io/fs 寫入介面） |
| `image.go` | `gogo image` 子指令 |
| `dotenv.go` | 自動載入 `.env` |
| `vt_windows.go`／`vt_other.go` | Windows 終端機的 VT 輸出 |
