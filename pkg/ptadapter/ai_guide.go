package ptadapter

// AIGuideMarkdown 是内置的《Hexgate 自定义 PT 站点 AI 适配说明》，
// 用户可在前端一键下载并交给大模型生成可直接导入的 .hexgate-site.json 适配包。
const AIGuideMarkdown = `# Hexgate 自定义 PT 站点适配开发规范（v1 · Goja JS 沙箱）

> 将本说明文档与目标 PT 站的页面 HTML 片段 / API 返回 JSON 一并发送给大模型，即可生成可直接导入 Hexgate 的 ` + "`*.hexgate-site.json`" + ` 适配包。

---

## 1. 适配包 JSON 结构（` + "`format_version: 1`" + `）

` + "```json" + `
{
  "format_version": 1,
  "id": "example-pt",
  "name": "Example PT",
  "version": "1.0.0",
  "description": "适配 Example PT 站点的搜索、最新列表与种子下载",
  "domains": ["example-pt.org"],
  "network_domains": ["api.example-pt.org"],
  "credential_domains": ["api.example-pt.org"],
  "operations": ["latest", "search", "rss", "download", "profile"],
  "settings_fields": [
    {
      "key": "passkey",
      "label": "RSS Passkey",
      "type": "password",
      "secret": true,
      "placeholder": "可选：用于 RSS 或直下种子"
    }
  ],
  "script": "function latest(ctx) { ... }"
}
` + "```" + `

### 字段说明
- ` + "`id`" + `：唯一标识，仅允许小写字母、数字、下划线和短横线（正则 ` + "`^[a-z0-9][a-z0-9_-]{0,63}$`" + `）。
- ` + "`domains`" + `：站点主域名数组（至少 1 个），自动允许网络访问与宿主凭据注入。
- ` + "`network_domains`" + `：可选，脚本需要访问的附加域名白名单（默认不注入凭据）。
- ` + "`credential_domains`" + `：可选，允许宿主跨域注入凭据的附加域名（**仅限标准 HTTPS 443 端口**）。
- ` + "`operations`" + `：声明脚本已实现的顶层函数，可选值：` + "`latest`" + `、` + "`search`" + `、` + "`rss`" + `、` + "`download`" + `、` + "`profile`" + `、` + "`messages`" + `。
- ` + "`settings_fields`" + `：可选的站点自定义扩展参数（导出适配包时永远不包含用户填写的本机值与密钥）。

---

## 2. 必须实现的脚本入口函数

每个在 ` + "`operations`" + ` 中声明的操作，都必须在 ` + "`script`" + ` 中定义同名顶层 JavaScript 函数 ` + "`function <op>(ctx)`" + `：

### ` + "`ctx`" + ` 上下文对象结构
` + "```js" + `
{
  base_url: "https://example-pt.org",   // 当前站点实例根地址
  rss_url: "...",                       // 可选自定义 RSS 地址
  settings: { passkey: "..." },         // 用户在 settings_fields 中填写的配置
  input: {
    query: "沙丘",                       // search 关键词
    imdb_id: "tt15239678",              // 可选 IMDb ID
    tmdb_id: 693134,                    // 可选 TMDB ID
    media_type: "movie",                // movie / tv
    page: 1,
    max_pages: 2,
    limit: 50,
    torrent_id: "123456",               // download 时传入的稳定种子 ID
    download_url: ""                    // 可选候选下载链接
  }
}
` + "```" + `

### 各函数标准返回格式
1. ` + "`latest(ctx)`" + ` / ` + "`search(ctx)`" + ` / ` + "`rss(ctx)`" + `：返回数组 ` + "`Array<Item>`" + `（或 ` + "`{ items: [...] }`" + `）：
   ` + "```js" + `
   {
     torrent_id: "123456",              // 必填：稳定唯一 ID
     title: "Dune.Part.Two.2024.2160p", // 必填：主标题
     subtitle: "沙丘2 / 简繁中字",        // 可选：副标题
     page_url: "https://example-pt.org/details.php?id=123456",
     download_url: "https://example-pt.org/download.php?id=123456",
     size_bytes: 21474836480,           // 整数（字节）
     seeders: 42,
     leechers: 3,
     publish_time: "2026-01-01T12:00:00Z",
     imdb_id: "tt15239678",
     free: true,                        // 是否免费（2xFree / Free）
     free_factor: 0.0,                  // 下载计费系数：0=Free, 0.5=50%, 1=正常
     hr: false,                         // 是否含 H&R 考核
     category: "movie"
   }
   ` + "```" + `
2. ` + "`download(ctx)`" + `：根据 ` + "`ctx.input.torrent_id`" + ` 或 ` + "`ctx.input.download_url`" + ` 拉取真实 ` + "`.torrent`" + ` 并返回：
   ` + "```js" + `
   return {
     torrent_base64: torrent_get(url),
     file_name: ctx.input.torrent_id + ".torrent"
   };
   ` + "```" + `
3. ` + "`profile(ctx)`" + `：返回用户统计对象：
   ` + "```js" + `
   return {
     username: "alice",
     user_level: "Power User",
     uploaded_bytes: 1099511627776,
     downloaded_bytes: 107374182400,
     ratio: 10.24,
     bonus: 12345.6,
     unread_messages: 0
   };
   ` + "```" + `

---

## 3. 沙箱内置辅助函数（禁止使用 Node/浏览器外部 API）

| 函数 | 说明 |
| :--- | :--- |
| ` + "`http_get(url, opts?)`" + ` | 发起受控 GET 请求，返回 ` + "`{ status, url, headers, body }`" + `。` + "`opts`" + ` 支持 ` + "`{ headers, auth }`" + `，其中 ` + "`auth`" + ` 可选 ` + "`\"all\" | \"cookie\" | \"authorization\" | \"api_key\" | \"none\"`" + `。 |
| ` + "`http_post(url, body, opts?)`" + ` | 发起受控 POST 请求（` + "`body`" + ` 为字符串或自动转 JSON 的对象）。 |
| ` + "`torrent_get(url, opts?)`" + ` | 拉取真实 ` + "`.torrent`" + ` 二进制并转 Base64（自动校验 2xx，上限 10 MB）。 |
| ` + "`html_select(html, css)`" + ` | CSS 选择器解析 HTML，返回 ` + "`[{ text, html, attrs, select(subCss) }]`" + `，支持链式子查询。 |
| ` + "`rss_items(xml)`" + ` | 解析 RSS 2.0 / Atom XML，返回 ` + "`[{ title, guid, page_url, download_url, size, publish_time, description }]`" + `。 |
| ` + "`json_parse(text)`" + ` / ` + "`json_stringify(val)`" + ` | JSON 解析与序列化。 |
| ` + "`absolute_url(path, base?)`" + ` | 将相对路径拼接为绝对 URL（默认以 ` + "`ctx.base_url`" + ` 为基准）。 |
| ` + "`url_encode(text)`" + ` | URL Query 参数编码。 |

---

## 4. 安全硬限制（违反将直接中断执行）

1. **严禁手动设置凭据头**：脚本调用 ` + "`http_get/http_post/torrent_get`" + ` 时**禁止**在 ` + "`opts.headers`" + ` 中传入 ` + "`Cookie`" + `、` + "`Authorization`" + `、` + "`X-API-Key`" + `，必须由宿主按 ` + "`opts.auth`" + ` 统一注入。
2. **严格域名白名单**：只能请求 ` + "`domains`" + ` 与 ` + "`network_domains`" + ` 内的域名；HTTP 重定向每一跳都会重新校验白名单并在跨域时剥离凭据。
3. **执行配额**：单次调用最多 **32 次 HTTP 请求**、单响应上限 **16 MB**、种子上限 **10 MB**、执行硬超时 **20 秒**、最大调用栈 **128 层**。
4. **生命周期安全**：新导入或替换的适配包默认停用；预览接口（Preview）仅允许执行只读操作，绝不触发下载器。

---

## 5. 完整最小可运行示例

` + "```js" + `
function parseSize(text) {
  var m = String(text || "").match(/([\d.]+)\s*(TB|TiB|GB|GiB|MB|MiB|KB|KiB)/i);
  if (!m) return 0;
  var n = parseFloat(m[1]);
  var u = m[2].toUpperCase();
  if (u.indexOf("T") === 0) return Math.round(n * 1099511627776);
  if (u.indexOf("G") === 0) return Math.round(n * 1073741824);
  if (u.indexOf("M") === 0) return Math.round(n * 1048576);
  return Math.round(n * 1024);
}

function search(ctx) {
  var q = url_encode(ctx.input.query || "");
  var resp = http_get(absolute_url("/api/torrents?q=" + q), { auth: "api_key" });
  if (resp.status !== 200) throw new Error("HTTP " + resp.status);
  var data = json_parse(resp.body);
  var list = (data && data.items) || [];
  return list.map(function (it) {
    return {
      torrent_id: String(it.id),
      title: String(it.title || ""),
      subtitle: String(it.subtitle || ""),
      page_url: absolute_url("/torrent/" + it.id),
      download_url: absolute_url("/download/" + it.id),
      size_bytes: Number(it.size || 0),
      seeders: Number(it.seeders || 0),
      leechers: Number(it.leechers || 0),
      free: Boolean(it.is_free),
      free_factor: it.is_free ? 0 : 1,
      hr: Boolean(it.has_hr)
    };
  });
}

function latest(ctx) {
  return search({
    base_url: ctx.base_url,
    rss_url: ctx.rss_url,
    settings: ctx.settings,
    input: { query: "", page: 1, max_pages: 1, limit: ctx.input.limit || 30 }
  });
}

function download(ctx) {
  var target = ctx.input.download_url || absolute_url("/download/" + encodeURIComponent(ctx.input.torrent_id));
  return {
    torrent_base64: torrent_get(target, { auth: "all" }),
    file_name: (ctx.input.torrent_id || "item") + ".torrent"
  };
}
` + "```" + `
`
