# 效能與 1000 QPS

這一輪針對高併發（目標 1000 QPS）與回應體積做了四類調整，全部不新增第三方套件。

## 已完成的優化

| 項目 | 位置 | 說明 |
| --- | --- | --- |
| 限流器 O(1) | `backend/forum/httpapi/ratelimit.go` | 每個 key 改用環狀佇列，`Allow()` 剔除過期項目與追加改為均攤 O(1)，不再每次重掃整個 slice |
| 貼文列表消除 N+1 | `backend/forum/httpapi/forum_handlers.go` | `author_nickname` 由 SQL projection 一次帶回；作者標籤改批次 `IN` 查詢 |
| 搜尋結果批次補資料 | `backend/forum/httpapi/search.go` | 與列表共用批次標籤與作者欄位，不再逐篇查詢 |
| Session 續期單次往返 | `backend/forum/session/session.go` | `Refresh()` 由 `Exists + Expire` 兩次 Redis 往返改為一次 `Expire().Result()` |
| gzip 回應壓縮 | `backend/forum/httpapi/gzip.go` | 僅對 JSON/HTML/CSS/JS/SVG 且 >1 KB 的 2xx 回應壓縮；`gzip.Writer` 以 `sync.Pool` 重用；`Accept-Encoding` 正確處理 `q=0` 與 `Upgrade` |

## 驗證

```powershell
cd backend
go test ./...
go vet ./...
go test ./forum/httpapi/ -run TestGzip -v
go test ./forum/httpapi/ -bench BenchmarkAllowLargeWindow -benchmem
```

基準測試（本機）`BenchmarkAllowLargeWindow` 約 `21 ns/op、0 B/op、0 allocs/op`。
`go test -race` 需要 CGO 與 C 編譯器；若環境 `CGO_ENABLED=0` 請先開啟。

## 壓測 1000 QPS 的注意事項

1. **預設限流會先擋下壓測**：`RATE_LIMIT_READ_REQUESTS` 預設 60 次／分鐘／IP。
   壓測環境請在 `backend/config/config.conf` 暫時調高（例如 `600000`），或從
   受信任代理後方以不同 IP 分流；壓測後記得調回。
2. **連線池與 MySQL**：`DB_MAX_OPEN_CONNS`（預設 20）遠低於 1000 QPS 所需；
   建議壓測時提高到 100–200，並確認 MySQL `max_connections` 足夠。
3. **Redis**：session 續期與限流都打 Redis；確認 `REDIS_ADDR` 為內網低延遲，
   必要時使用連線池與 keepalive。
4. **反向代理**：nginx/Caddy 需開啟 upstream keepalive 與 HTTP/1.1；HTTPS 終止
   在代理層時，應用層加密（`API_ENCRYPTION_MODE`）仍可提供 body 機密性。
5. **壓測工具**：可用 `hey`、`wrk` 或 `k6`（外部工具，不加入本專案依賴），例如：

```bash
hey -z 60s -c 200 -q 10 -H "Accept-Encoding: gzip" \
  "http://<host>/api/forum/posts?limit=25&offset=0"
```

6. **觀察點**：`/api/admin/monitor`、`forum_request_metrics`、MySQL slow log 與
   Go pprof（若部署有掛載）可確認瓶頸在 DB、Redis 或 CPU。gzip 只在回應大於
   1 KB 時啟用，小 JSON 錯誤回應不付壓縮成本。
