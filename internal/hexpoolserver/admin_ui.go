package hexpoolserver

const adminLoginHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>HexPool 片库志 · 私密网关登录</title>
<style>
  :root {
    --bg: #f6f3ec;
    --bg-2: #efebe2;
    --surface: #ffffff;
    --surface-2: #faf8f3;
    --border: #e4ded2;
    --text: #1b1917;
    --text-2: #44403c;
    --muted: #78716c;
    --accent: #c85a32;
    --accent-hover: #a84623;
    --accent-soft: rgba(200,90,50,.11);
    --bad: #b91c1c;
    --font-display: "Songti SC", "STSong", "Noto Serif SC", Georgia, "Times New Roman", serif;
    --font-sans: -apple-system, BlinkMacSystemFont, "PingFang SC", "Helvetica Neue", Arial, sans-serif;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0; min-height: 100vh; display: flex; flex-direction: column;
    font-family: var(--font-sans);
    background: var(--bg); color: var(--text);
    -webkit-font-smoothing: antialiased;
  }
  .top-bar {
    height: 62px; background: var(--surface); border-bottom: 1px solid var(--border);
    display: flex; align-items: center; justify-content: space-between; padding: 0 28px;
  }
  .brand {
    display: inline-flex; align-items: center; gap: 11px;
    font-family: var(--font-display); font-weight: 700; font-size: 20px; letter-spacing: .02em;
    color: var(--text);
  }
  .hex-mark { width: 28px; height: 28px; display: inline-flex; flex-shrink: 0; }
  .hex-mark svg { width: 100%; height: 100%; display: block; }
  .top-note { font-size: 12.5px; color: var(--muted); }
  .main {
    flex: 1; display: flex; align-items: center; justify-content: center; padding: 32px 16px;
  }
  .login-card {
    width: 100%; max-width: 410px; background: var(--surface); border: 1px solid var(--border);
    border-radius: 8px; padding: 32px 30px; box-shadow: 0 12px 32px rgba(40,30,18,.08);
  }
  .kicker {
    display: inline-block; font-size: 11px; font-weight: 700; letter-spacing: .08em;
    text-transform: uppercase; color: var(--accent); background: var(--accent-soft);
    padding: 3px 8px; border-radius: 4px; margin-bottom: 12px;
  }
  h1 {
    margin: 0 0 6px; font-family: var(--font-display); font-size: 24px; font-weight: 700;
    color: var(--text); letter-spacing: -.01em;
  }
  .desc { margin: 0 0 24px; color: var(--muted); font-size: 13.5px; line-height: 1.55; }
  label { display: block; font-size: 12.5px; font-weight: 600; color: var(--text-2); margin-bottom: 6px; }
  input {
    width: 100%; font-size: 14px; border-radius: 6px; border: 1px solid var(--border);
    background: var(--surface-2); color: var(--text); padding: 10px 12px; margin-bottom: 16px;
    outline: none; transition: border-color .15s, box-shadow .15s, background .15s;
  }
  input:focus {
    background: #fff; border-color: var(--accent);
    box-shadow: 0 0 0 3px rgba(200,90,50,.14);
  }
  button {
    width: 100%; font-size: 14.5px; font-weight: 600; border-radius: 6px; border: none;
    background: var(--accent); color: #fff; padding: 11px 16px; cursor: pointer;
    transition: background .15s, transform .12s;
  }
  button:hover:not(:disabled) { background: var(--accent-hover); }
  button:active:not(:disabled) { transform: scale(.99); }
  button:disabled { opacity: .6; cursor: not-allowed; }
  .err {
    margin-bottom: 16px; padding: 10px 12px; border-radius: 6px; font-size: 13px;
    background: #fef2f2; border: 1px solid #fecaca; color: var(--bad);
    display: none;
  }
  .err.show { display: block; }
</style>
</head>
<body>
<header class="top-bar">
  <span class="brand">
    <span class="hex-mark" aria-hidden="true">
      <svg viewBox="0 0 36 36" fill="none">
        <defs><linearGradient id="hx_login" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#c85a32"/><stop offset="100%" stop-color="#9a3412"/></linearGradient></defs>
        <polygon points="18,2 32,10 32,26 18,34 4,26 4,10" stroke="url(#hx_login)" stroke-width="2.5" fill="url(#hx_login)" fill-opacity="0.14"/>
        <polygon points="18,10 25,14 25,22 18,26 11,22 11,14" fill="url(#hx_login)"/>
      </svg>
    </span>
    <span>HexPool 片库志</span>
  </span>
  <span class="top-note">审批制 · 零 Cookie 中转</span>
</header>
<main class="main">
  <form class="login-card" id="loginForm" autocomplete="on">
    <span class="kicker">Private Gateway</span>
    <h1>私密网关登录</h1>
    <p class="desc">请输入管理员账号与密码以管理片库画廊、成员节点与算签审计。</p>
    <div id="err" class="err"></div>
    <label for="username">用户名</label>
    <input id="username" name="username" type="text" value="admin" required autocomplete="username" />
    <label for="password">密码</label>
    <input id="password" name="password" type="password" required autocomplete="current-password" autofocus />
    <button id="submitBtn" type="submit">进入控制台</button>
  </form>
</main>
<script>
document.getElementById('loginForm').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  const errEl = document.getElementById('err');
  const btn = document.getElementById('submitBtn');
  errEl.className = 'err';
  errEl.textContent = '';
  btn.disabled = true;
  btn.textContent = '验证中...';
  try {
    const res = await fetch('/hexpool/admin/api/login', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        username: document.getElementById('username').value.trim(),
        password: document.getElementById('password').value,
      }),
    });
    const data = await res.json().catch(() => ({}));
    if (!res.ok) throw new Error(data.error || ('登录失败 (HTTP ' + res.status + ')'));
    window.location.reload();
  } catch (e) {
    errEl.textContent = e.message || '登录失败';
    errEl.className = 'err show';
    btn.disabled = false;
    btn.textContent = '进入控制台';
  }
});
</script>
</body>
</html>`

const adminConsoleHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>HexPool 片库志 · 私密网关控制台</title>
<style>
  :root {
    --bg: #f6f3ec;
    --bg-2: #efebe2;
    --surface: #ffffff;
    --surface-2: #faf8f3;
    --border: #e4ded2;
    --border-strong: #c85a32;
    --text: #1b1917;
    --text-2: #44403c;
    --muted: #78716c;
    --accent: #c85a32;
    --accent-hover: #a84623;
    --accent-soft: rgba(200,90,50,.11);
    --accent-text: #ffffff;
    --good: #15803d;
    --good-soft: rgba(21,128,61,.12);
    --warn: #b45309;
    --warn-soft: rgba(180,83,9,.12);
    --bad: #b91c1c;
    --bad-soft: rgba(185,28,28,.11);
    --shadow: 0 8px 24px rgba(40,30,18,.07);
    --shadow-hover: 0 14px 28px rgba(40,30,18,.12);
    --font-display: "Songti SC", "STSong", "Noto Serif SC", Georgia, "Times New Roman", serif;
    --font-sans: -apple-system, BlinkMacSystemFont, "PingFang SC", "Helvetica Neue", Arial, sans-serif;
  }
  * { box-sizing: border-box; }
  html, body { margin: 0; padding: 0; min-height: 100vh; }
  body {
    font-family: var(--font-sans);
    background: var(--bg);
    color: var(--text);
    -webkit-font-smoothing: antialiased;
  }

  /* ---- Editorial Top Header ---- */
  .gallery-header {
    position: sticky; top: 0; z-index: 60;
    background: var(--surface); border-bottom: 1px solid var(--border);
    padding: 0 28px;
  }
  .gallery-header-inner {
    max-width: 1320px; margin: 0 auto; min-height: 62px;
    display: flex; align-items: center; justify-content: space-between; gap: 16px; flex-wrap: wrap;
    padding: 8px 0;
  }
  .header-left { display: flex; align-items: center; gap: 22px; flex-wrap: wrap; }
  .gallery-brand {
    display: inline-flex; align-items: center; gap: 11px; cursor: pointer; user-select: none;
  }
  .hex-mark { width: 30px; height: 30px; display: inline-flex; align-items: center; justify-content: center; flex-shrink: 0; }
  .hex-mark svg { width: 100%; height: 100%; display: block; }
  .gallery-title {
    font-family: var(--font-display); font-size: 21px; font-weight: 700; letter-spacing: .02em;
    color: var(--text); line-height: 1;
  }
  .gallery-nav { display: flex; align-items: center; gap: 4px; flex-wrap: wrap; }
  .nav-link {
    border: none; background: transparent; color: var(--muted);
    padding: 7px 13px; border-radius: 6px; font-size: 13.5px; font-weight: 600;
    cursor: pointer; display: inline-flex; align-items: center; gap: 6px;
    transition: background .15s, color .15s;
  }
  .nav-link:hover { color: var(--text); background: var(--surface-2); }
  .nav-link.active { color: var(--accent); background: var(--accent-soft); }
  .nav-badge {
    font-size: 11px; font-weight: 700; padding: 1px 6px; border-radius: 999px;
    background: var(--accent); color: #fff; line-height: 1.3;
  }
  .header-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  .user-tag {
    font-size: 12px; font-weight: 600; color: var(--text-2);
    padding: 5px 10px; border-radius: 6px; background: var(--bg-2); border: 1px solid var(--border);
  }

  /* ---- Parchment Live Status Strip ---- */
  .gallery-strip {
    background: var(--bg-2); border-bottom: 1px solid var(--border); padding: 10px 28px;
  }
  .gallery-strip-inner {
    max-width: 1320px; margin: 0 auto;
    display: flex; align-items: center; justify-content: space-between;
    gap: 12px; flex-wrap: wrap; font-size: 12.5px; color: var(--text-2);
  }
  .gallery-stats-inline { display: flex; gap: 18px; flex-wrap: wrap; align-items: center; }
  .strip-metric {
    display: inline-flex; align-items: center; gap: 5px;
    font-variant-numeric: tabular-nums;
  }
  .strip-metric strong { color: var(--text); font-weight: 700; }
  .strip-metric.clickable { cursor: pointer; transition: color .15s; }
  .strip-metric.clickable:hover { color: var(--accent); }
  .strip-metric.clickable:hover strong { color: var(--accent); }
  .strip-metric.alert { color: var(--accent); font-weight: 600; }
  .strip-metric.alert strong { color: var(--accent); }
  .strip-note { color: var(--muted); font-size: 12px; letter-spacing: .02em; }

  /* ---- Main Container ---- */
  .gallery-main { max-width: 1320px; margin: 0 auto; padding: 26px 28px 72px; }
  .msg {
    margin-bottom: 16px; padding: 11px 14px; border-radius: 6px; font-size: 13.5px;
    display: none; font-weight: 500;
  }
  .msg.show { display: block; }
  .msg.ok { background: #ecfdf5; border: 1px solid #bbf7d0; color: #166534; }
  .msg.err { background: #fef2f2; border: 1px solid #fecaca; color: var(--bad); }

  /* ---- Editorial Intro Heading ---- */
  .gallery-intro {
    display: flex; align-items: flex-end; justify-content: space-between; gap: 16px; flex-wrap: wrap;
    margin-bottom: 20px; padding-bottom: 16px; border-bottom: 1px solid var(--border);
  }
  .gallery-intro h1 {
    margin: 0; font-family: var(--font-display); font-size: 29px; font-weight: 700;
    letter-spacing: -.01em; color: var(--text); line-height: 1.2;
  }
  .gallery-intro p { margin: 5px 0 0; font-size: 13.5px; color: var(--muted); }
  .intro-actions { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }

  /* ---- Controls & Buttons ---- */
  input, select, button {
    font-family: var(--font-sans); font-size: 13px; border-radius: 6px;
    border: 1px solid var(--border); background: var(--surface); color: var(--text);
    padding: 7px 12px;
  }
  input:focus, select:focus {
    outline: none; border-color: var(--accent);
    box-shadow: 0 0 0 3px rgba(200,90,50,.12);
  }
  button {
    cursor: pointer; font-weight: 600;
    transition: background .15s, border-color .15s, color .15s;
  }
  button:hover:not(:disabled) { border-color: #cfc6b6; background: var(--surface-2); }
  button.primary {
    background: var(--accent); border-color: var(--accent); color: var(--accent-text);
  }
  button.primary:hover:not(:disabled) { background: var(--accent-hover); border-color: var(--accent-hover); }
  button.ink {
    background: var(--text); border-color: var(--text); color: #fff;
  }
  button.ink:hover:not(:disabled) { background: #292524; border-color: #292524; }
  button.good { background: var(--good); border-color: var(--good); color: #fff; }
  button.good:hover:not(:disabled) { background: #166534; border-color: #166534; }
  button.danger { background: var(--surface); border-color: #f3c4c4; color: var(--bad); }
  button.danger:hover:not(:disabled) { background: #fef2f2; border-color: #ef4444; }
  button.ghost { background: transparent; border-color: var(--border); color: var(--text-2); }
  button.ghost:hover:not(:disabled) { background: var(--bg-2); color: var(--text); }
  button.sm { font-size: 12px; padding: 5px 10px; }
  button:disabled { opacity: .5; cursor: not-allowed; }

  /* ---- Filter Bar & Editorial Segmented Controls ---- */
  .filter-bar {
    display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap;
    margin-bottom: 22px;
  }
  .filter-left, .filter-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  .seg-ctrl {
    display: inline-flex; padding: 3px; gap: 2px; border-radius: 6px;
    background: var(--surface); border: 1px solid var(--border);
  }
  .seg-ctrl button {
    border: none; background: transparent; color: var(--muted); padding: 6px 12px;
    border-radius: 4px; font-size: 12.5px; font-weight: 600; cursor: pointer; white-space: nowrap;
  }
  .seg-ctrl button:hover { color: var(--text); background: var(--surface-2); }
  .seg-ctrl button.active {
    background: var(--accent); color: var(--accent-text);
  }
  .search-form {
    display: inline-flex; align-items: center; gap: 6px;
    background: var(--surface); border: 1px solid var(--border); border-radius: 6px;
    padding: 2px 4px 2px 10px;
  }
  .search-form:focus-within {
    border-color: var(--accent); box-shadow: 0 0 0 3px rgba(200,90,50,.12);
  }
  .search-form input {
    border: none; background: transparent; padding: 5px 4px; min-width: 210px;
    box-shadow: none; font-size: 13px;
  }
  .search-form input:focus { box-shadow: none; border-color: transparent; }
  .search-clear {
    border: none; background: transparent; color: var(--muted); padding: 4px 7px; font-size: 12px;
  }
  .search-clear:hover { color: var(--text); background: var(--surface-2); }
  .toggle-pill {
    display: inline-flex; align-items: center; gap: 6px; padding: 6px 11px;
    border-radius: 6px; border: 1px solid var(--border); background: var(--surface);
    font-size: 12.5px; font-weight: 600; color: var(--text-2); cursor: pointer; user-select: none;
  }
  .toggle-pill.on { border-color: var(--good); color: var(--good); background: var(--good-soft); }
  .toggle-pill input[type=checkbox] { width: auto; margin: 0; accent-color: var(--good); }
  .select-ctrl {
    border-radius: 6px; padding: 6px 11px; font-size: 12.5px; font-weight: 600;
    border: 1px solid var(--border); color: var(--text-2); background: var(--surface);
  }

  .wall-banner {
    display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap;
    margin-bottom: 18px; padding: 11px 16px; border-radius: 6px; font-size: 13px;
    background: var(--surface); border: 1px solid var(--border); border-left: 3px solid var(--accent);
    color: var(--text-2); box-shadow: var(--shadow);
  }
  .wall-banner.warn { border-left-color: var(--warn); background: #fdfaf2; }

  /* ---- Matted Editorial Poster Wall ---- */
  .poster-grid {
    display: grid; grid-template-columns: repeat(auto-fill, minmax(186px, 1fr)); gap: 26px 20px;
  }
  .p-card {
    display: flex; flex-direction: column; cursor: pointer; min-width: 0;
    background: var(--surface); border: 1px solid var(--border); border-radius: 6px;
    padding: 10px; box-shadow: var(--shadow);
    transition: transform .2s ease, box-shadow .2s ease, border-color .2s ease;
  }
  .p-card:hover {
    transform: translateY(-4px);
    border-color: var(--accent);
    box-shadow: var(--shadow-hover);
  }
  .p-poster {
    position: relative; width: 100%; aspect-ratio: 2 / 3; border-radius: 3px;
    overflow: hidden; background: #ebe6dc;
  }
  .p-poster img {
    width: 100%; height: 100%; object-fit: cover; display: block;
    transition: transform .32s ease;
  }
  .p-card:hover .p-poster img { transform: scale(1.03); }
  .poster-fallback {
    position: absolute; inset: 0; display: flex; flex-direction: column; align-items: center;
    justify-content: center; padding: 18px 14px; text-align: center; gap: 9px;
    background:
      radial-gradient(circle at 50% 28%, rgba(200,90,50,.13), transparent 58%),
      linear-gradient(165deg, #f3ede2 0%, #e4dccb 100%);
    color: var(--text);
  }
  .poster-fallback-hex {
    width: 44px; height: 44px; opacity: .72;
  }
  .poster-fallback-badge {
    font-size: 10px; font-weight: 700; letter-spacing: .12em; text-transform: uppercase;
    padding: 2px 8px; border-radius: 3px; border: 1px solid rgba(200,90,50,.35);
    color: var(--accent); background: rgba(255,255,255,.55);
  }
  .poster-fallback-title {
    font-family: var(--font-display); font-size: 15px; font-weight: 700; line-height: 1.35;
    color: var(--text);
    display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden;
    word-break: break-word;
  }
  .poster-fallback-id {
    font-size: 11px; color: var(--muted);
  }

  .p-meta-block {
    padding: 11px 2px 2px; display: flex; flex-direction: column; flex: 1;
  }
  .p-title {
    font-family: var(--font-display); font-size: 16px; font-weight: 700; color: var(--text);
    line-height: 1.28; white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
    transition: color .15s;
  }
  .p-card:hover .p-title { color: var(--accent); }
  .p-sub {
    margin-top: 4px; margin-bottom: 9px; font-size: 12px; color: var(--muted);
    display: flex; justify-content: space-between; align-items: center; gap: 6px;
    font-variant-numeric: tabular-nums;
  }
  .p-rating { color: var(--text-2); font-weight: 600; }
  .gallery-stamps {
    margin-top: auto; padding-top: 9px; border-top: 1px solid #f0ece3;
    display: flex; align-items: center; justify-content: space-between; gap: 6px; font-size: 11.5px;
    font-variant-numeric: tabular-nums;
  }
  .stamp-group { display: flex; gap: 4px; flex-wrap: wrap; min-width: 0; }
  .gallery-stamp {
    font-size: 10.5px; font-weight: 700; letter-spacing: .03em; padding: 2px 6px;
    border: 1px solid var(--border); border-radius: 3px; color: var(--text-2);
    background: var(--surface-2); white-space: nowrap;
  }
  .gallery-stamp.accent {
    border-color: rgba(200,90,50,.32); color: var(--accent); background: var(--accent-soft);
  }
  .holder-stat {
    display: inline-flex; align-items: center; gap: 5px; font-weight: 600;
    color: var(--muted); white-space: nowrap; flex-shrink: 0;
  }
  .holder-stat.on { color: var(--good); }

  /* ---- Status Dots & Pills ---- */
  .dot {
    display: inline-block; width: 7px; height: 7px; border-radius: 50%;
    background: #a8a29e; flex-shrink: 0; margin-right: 6px;
  }
  .dot.on { background: var(--good); box-shadow: 0 0 0 3px var(--good-soft); }
  .dot.tight { margin-right: 0; }

  .pill {
    display: inline-flex; align-items: center; gap: 4px; padding: 2px 9px;
    border-radius: 4px; font-size: 11.5px; font-weight: 600; white-space: nowrap;
    border: 1px solid transparent;
  }
  .pill.approved, .pill.ok { background: var(--good-soft); color: var(--good); border-color: rgba(21,128,61,.2); }
  .pill.pending, .pill.warn { background: var(--warn-soft); color: var(--warn); border-color: rgba(180,83,9,.22); }
  .pill.rejected, .pill.revoked, .pill.failed { background: var(--bad-soft); color: var(--bad); border-color: rgba(185,28,28,.2); }
  .pill.info, .pill.accent { background: var(--accent-soft); color: var(--accent); border-color: rgba(200,90,50,.22); }
  .pill.muted { background: var(--surface-2); color: var(--text-2); border-color: var(--border); }

  /* ---- Tables & Editorial Cards ---- */
  .card {
    background: var(--surface); border: 1px solid var(--border);
    border-radius: 6px; padding: 18px; box-shadow: var(--shadow);
    overflow-x: auto;
  }
  .panel-bar {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    flex-wrap: wrap; margin-bottom: 14px; padding-bottom: 12px; border-bottom: 1px solid var(--border);
  }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { text-align: left; padding: 11px 12px; border-bottom: 1px solid var(--border); vertical-align: middle; }
  th {
    color: var(--muted); font-weight: 700; font-size: 11.5px; text-transform: uppercase;
    letter-spacing: .04em; background: var(--surface-2);
  }
  tbody tr:hover { background: #fbf9f4; }
  .table-wrap { overflow-x: auto; }
  .row-actions { display: flex; gap: 6px; flex-wrap: wrap; align-items: center; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; }
  .sub { color: var(--muted); font-size: 12px; }
  .online-text { color: var(--good); font-weight: 700; }
  .link-btn {
    background: none; border: none; padding: 0; color: var(--text); font: inherit;
    font-weight: 700; text-align: left; cursor: pointer; display: inline-flex; align-items: center;
  }
  .link-btn:hover { color: var(--accent); text-decoration: underline; background: none; }
  .pager {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    margin-top: 22px; padding-top: 14px; border-top: 1px solid var(--border); flex-wrap: wrap;
  }
  .empty-box {
    padding: 52px 16px; text-align: center; color: var(--muted); font-size: 14px;
    border: 1px dashed #d6cec0; border-radius: 6px; background: var(--surface-2);
  }

  /* ---- Editorial Modals ---- */
  .modal-bg {
    position: fixed; inset: 0; background: rgba(27,25,23,.56); backdrop-filter: blur(3px);
    display: none; align-items: center; justify-content: center; padding: 20px; z-index: 100;
  }
  .modal-bg.show { display: flex; }
  #nodeDetailModal { z-index: 120; }
  #tmdbModal { z-index: 130; }
  .modal {
    width: 100%; max-width: 450px; background: var(--surface); border: 1px solid var(--border);
    border-radius: 8px; padding: 24px 26px; box-shadow: 0 28px 64px rgba(27,25,23,.26);
    color: var(--text);
  }
  .modal.modal-lg {
    max-width: 940px; max-height: 89vh; display: flex; flex-direction: column;
    padding: 0; overflow: hidden;
  }
  .modal-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 12px;
    padding: 16px 24px; background: var(--surface-2); border-bottom: 1px solid var(--border);
    flex-wrap: wrap;
  }
  .modal-hd-title { display: flex; align-items: center; gap: 9px; flex-wrap: wrap; min-width: 0; }
  .modal-hd h2 {
    margin: 0; font-family: var(--font-display); font-size: 19px; font-weight: 700; color: var(--text);
  }
  .modal-body { padding: 0; overflow-y: auto; flex: 1; background: var(--surface); }
  .modal-body.padded { padding: 20px 24px 26px; }
  .modal h2 {
    margin: 0 0 10px; font-family: var(--font-display); font-size: 20px; font-weight: 700; color: var(--text);
  }
  .modal label.fld { display: block; font-size: 12.5px; font-weight: 600; color: var(--text-2); margin: 12px 0 5px; }
  .modal input:not([type=checkbox]) { width: 100%; margin-bottom: 4px; background: var(--surface-2); }
  .modal input:not([type=checkbox]):focus { background: #fff; }
  .modal-actions { display: flex; gap: 8px; justify-content: flex-end; margin-top: 18px; flex-wrap: wrap; align-items: center; }
  .check-line { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--muted); cursor: pointer; user-select: none; }
  .check-line input[type=checkbox] { width: auto; margin: 0; accent-color: var(--accent); }
  .tmdb-stat-box {
    background: var(--surface-2); border: 1px solid var(--border); border-radius: 6px;
    padding: 10px 12px; margin-top: 14px; font-size: 12.5px; color: var(--muted);
    display: flex; flex-wrap: wrap; gap: 12px;
  }
  .tmdb-stat-box strong { color: var(--text); }

  /* ---- Editorial Split Media Detail Modal ---- */
  .md-head {
    padding: 24px 28px; background: var(--surface-2); border-bottom: 1px solid var(--border);
    display: flex; gap: 22px; align-items: flex-start;
  }
  .md-poster-frame {
    width: 148px; flex-shrink: 0; background: #fff; border: 1px solid var(--border);
    border-radius: 4px; padding: 6px; box-shadow: 0 8px 20px rgba(40,30,18,.1);
  }
  .md-poster {
    width: 100%; aspect-ratio: 2 / 3; border-radius: 2px; overflow: hidden;
    position: relative; background: #ebe6dc;
  }
  .md-poster img { width: 100%; height: 100%; object-fit: cover; display: block; }
  .md-info { flex: 1; min-width: 0; }
  .md-title-row {
    display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; flex-wrap: wrap;
  }
  .md-title {
    margin: 0; font-family: var(--font-display); font-size: 26px; font-weight: 700;
    line-height: 1.22; color: var(--text);
  }
  .md-year { font-family: var(--font-sans); font-size: 15px; font-weight: 500; color: var(--muted); margin-left: 6px; }
  .md-subline {
    margin-top: 5px; display: flex; flex-wrap: wrap; align-items: center; gap: 8px;
    font-size: 12.5px; color: var(--muted);
  }
  .md-tmdb-link { color: var(--accent); text-decoration: none; font-weight: 600; }
  .md-tmdb-link:hover { text-decoration: underline; }
  .md-chips {
    margin-top: 12px; display: flex; flex-wrap: wrap; gap: 6px; align-items: center;
  }
  .md-overview {
    margin: 12px 0 0; font-size: 13px; line-height: 1.65; color: var(--text-2);
    max-height: 88px; overflow-y: auto;
  }
  .md-stats {
    margin-top: 14px; display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 8px;
  }
  .md-stat-box {
    background: var(--surface); border: 1px solid var(--border); border-radius: 5px;
    padding: 8px 10px;
  }
  .md-stat-box .k { font-size: 11px; color: var(--muted); }
  .md-stat-box .v { font-size: 14px; font-weight: 700; color: var(--text); margin-top: 2px; font-variant-numeric: tabular-nums; }
  .md-body { padding: 22px 28px 28px; background: var(--surface); }
  .md-section-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    margin: 0 0 14px; flex-wrap: wrap;
  }
  .md-section-hd h3 {
    margin: 0; font-family: var(--font-display); font-size: 18px; font-weight: 700; color: var(--text);
  }

  /* ---- Version & Episode Cards ---- */
  .ver-list { display: flex; flex-direction: column; gap: 10px; }
  .ver-item {
    background: var(--surface-2); border: 1px solid var(--border); border-left: 3px solid #d6cec0;
    border-radius: 6px; padding: 12px 14px;
  }
  .ver-item.is-online { border-left-color: var(--good); }
  .ver-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
  .ver-name { font-size: 13px; font-weight: 700; word-break: break-all; color: var(--text); }
  .ver-badges { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 6px; align-items: center; }
  .holders-row {
    display: flex; flex-wrap: wrap; gap: 7px; align-items: center;
    margin-top: 10px; padding-top: 9px; border-top: 1px dashed var(--border);
  }
  .holder-chip {
    display: inline-flex; align-items: center; gap: 6px; padding: 4px 10px; border-radius: 999px;
    font-size: 12px; font-weight: 600; background: var(--surface);
    border: 1px solid var(--border); color: var(--text); cursor: pointer;
  }
  .holder-chip:hover { border-color: var(--accent); color: var(--accent); background: #fff; }

  .season-tabs { display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 16px; }
  .season-tab {
    border: 1px solid var(--border); border-radius: 6px; padding: 6px 14px;
    font-size: 12.5px; font-weight: 600; color: var(--text-2); background: var(--surface);
    cursor: pointer; user-select: none; transition: all .15s;
  }
  .season-tab:hover { border-color: var(--accent); color: var(--accent); }
  .season-tab.active { background: var(--accent); border-color: var(--accent); color: #fff; }
  .season-tab.active .sub { color: rgba(255,255,255,.82); }

  .ep-card {
    background: var(--surface); border: 1px solid var(--border); border-radius: 6px;
    margin-bottom: 12px; overflow: hidden;
  }
  .ep-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    padding: 10px 14px; background: var(--surface-2); border-bottom: 1px solid var(--border);
    flex-wrap: wrap;
  }
  .ep-code {
    display: inline-block; padding: 2px 8px; border-radius: 4px;
    background: var(--text); color: #fff; font-weight: 700; font-size: 12px;
  }
  .ep-body { padding: 12px 14px; display: flex; flex-direction: column; gap: 8px; }

  /* ---- Node Detail Modal Stats & Tabs ---- */
  .detail-stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px; margin-bottom: 18px; }
  .detail-stat { background: var(--surface-2); border: 1px solid var(--border); border-radius: 6px; padding: 12px 14px; }
  .detail-stat .k { color: var(--muted); font-size: 12px; font-weight: 600; }
  .detail-stat .v { font-size: 18px; font-weight: 800; margin-top: 4px; color: var(--text); font-variant-numeric: tabular-nums; }
  .inner-tabs { display: flex; gap: 8px; margin-bottom: 14px; flex-wrap: wrap; }
  .inner-tab {
    padding: 6px 14px; border-radius: 6px; border: 1px solid var(--border);
    background: var(--surface); color: var(--text-2); font-size: 12.5px; font-weight: 600; cursor: pointer;
  }
  .inner-tab:hover { border-color: var(--accent); color: var(--accent); }
  .inner-tab.active { background: var(--accent); border-color: var(--accent); color: #fff; }

  @media (max-width: 780px) {
    .gallery-header, .gallery-strip { padding-left: 14px; padding-right: 14px; }
    .gallery-main { padding: 18px 14px 56px; }
    .gallery-intro h1 { font-size: 24px; }
    .poster-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px 12px; }
    .search-form input { min-width: 150px; }
    .md-head { flex-direction: column; padding: 18px; }
    .md-poster-frame { width: 120px; }
    .md-stats { grid-template-columns: repeat(2, minmax(0, 1fr)); }
    .md-body { padding: 16px; }
  }
</style>
</head>
<body>

<header class="gallery-header">
  <div class="gallery-header-inner">
    <div class="header-left">
      <div class="gallery-brand" onclick="switchTab('resources')" title="返回片库画廊">
        <span class="hex-mark" aria-hidden="true">
          <svg viewBox="0 0 36 36" fill="none">
            <defs><linearGradient id="hx_nav" x1="0" y1="0" x2="1" y2="1"><stop offset="0%" stop-color="#c85a32"/><stop offset="100%" stop-color="#9a3412"/></linearGradient></defs>
            <polygon points="18,2 32,10 32,26 18,34 4,26 4,10" stroke="url(#hx_nav)" stroke-width="2.5" fill="url(#hx_nav)" fill-opacity="0.14"/>
            <polygon points="18,10 25,14 25,22 18,26 11,22 11,14" fill="url(#hx_nav)"/>
          </svg>
        </span>
        <span class="gallery-title">HexPool 片库志</span>
      </div>
      <nav class="gallery-nav">
        <button type="button" class="nav-link active" data-tab="resources" onclick="switchTab('resources')">片库画廊</button>
        <button type="button" class="nav-link" data-tab="nodes" onclick="switchTab('nodes')">成员节点 <span id="navPendingBadge" class="nav-badge" style="display:none">0</span></button>
        <button type="button" class="nav-link" data-tab="invites" onclick="switchTab('invites')">邀请码</button>
        <button type="button" class="nav-link" data-tab="audits" onclick="switchTab('audits')">算签审计</button>
      </nav>
    </div>
    <div class="header-right">
      <span class="user-tag" id="userTag">admin</span>
      <button type="button" class="sm" onclick="openTmdbModal()">TMDB 设置</button>
      <button type="button" class="sm primary" onclick="refreshAll()">刷新数据</button>
      <button type="button" class="sm ghost" onclick="openPwdModal()">修改密码</button>
      <button type="button" class="sm danger" onclick="logout()">退出</button>
    </div>
  </div>
</header>

<div class="gallery-strip">
  <div class="gallery-strip-inner">
    <div class="gallery-stats-inline">
      <span class="strip-metric clickable" onclick="switchTab('nodes')">
        <span class="dot on tight" id="stripOnlineDot"></span>在线节点 <strong id="mNodes">-</strong>
      </span>
      <span class="strip-metric clickable" onclick="switchTab('resources')">收录影视 <strong id="mTitles">-</strong> 部</span>
      <span class="strip-metric clickable" onclick="switchTab('resources')">唯一片源 <strong id="mRes">-</strong> 个</span>
      <span class="strip-metric">持有副本 <strong id="mHolders">-</strong> 条</span>
      <span class="strip-metric clickable" id="mUnmatchedChip" style="display:none" onclick="openUnmatchedFromStrip()">未识别 <strong id="mUnmatched">0</strong> 个</span>
      <span class="strip-metric clickable alert" id="mPendingChip" style="display:none" onclick="switchTab('nodes')">待审批 <strong id="mPending">0</strong> 个</span>
    </div>
    <span class="strip-note">审批制 · 零 Cookie 中转</span>
  </div>
</div>

<main class="gallery-main">
  <div id="msg" class="msg"></div>
  <div id="panel">正在加载网关数据...</div>
</main>

<!-- Change Password Modal -->
<div class="modal-bg" id="pwdModal" onclick="if(event.target===this)closePwdModal()">
  <form class="modal" id="pwdForm">
    <h2>修改管理员密码</h2>
    <label class="fld" for="oldPwd">原密码</label>
    <input id="oldPwd" type="password" placeholder="输入原密码" required autocomplete="current-password" />
    <label class="fld" for="newPwd">新密码（至少 8 位）</label>
    <input id="newPwd" type="password" placeholder="输入新密码" required minlength="8" autocomplete="new-password" />
    <label class="fld" for="newPwd2">确认新密码</label>
    <input id="newPwd2" type="password" placeholder="再次输入新密码" required minlength="8" autocomplete="new-password" />
    <div class="modal-actions">
      <button type="button" onclick="closePwdModal()">取消</button>
      <button class="primary" type="submit">保存密码</button>
    </div>
  </form>
</div>

<!-- TMDB Settings Modal -->
<div class="modal-bg" id="tmdbModal" onclick="if(event.target===this)closeTmdbModal()">
  <form class="modal" id="tmdbForm" style="max-width:560px">
    <h2>TMDB 海报墙设置</h2>
    <div class="sub">配置 TMDB API Key（支持 v3 Key 或 v4 Read Access Token）后，网关将在后台自动拉取并本地缓存作品海报、中文片名、评分与简介。</div>
    <label class="fld" for="tmdbApiKey">TMDB API Key / Read Access Token</label>
    <input id="tmdbApiKey" type="password" placeholder="输入新 Key（留空保持不变）" autocomplete="off" />
    <label class="check-line"><input id="tmdbClearKey" type="checkbox" /> 清除已保存的 Key</label>
    <label class="fld" for="tmdbApiBase">TMDB API 地址（可选反代）</label>
    <input id="tmdbApiBase" type="text" placeholder="https://api.themoviedb.org/3" />
    <label class="fld" for="tmdbImageBase">海报图片地址（可选反代）</label>
    <input id="tmdbImageBase" type="text" placeholder="https://image.tmdb.org/t/p/w342" />
    <label class="fld" for="tmdbProxy">HTTP / SOCKS5 代理（可选）</label>
    <input id="tmdbProxy" type="text" placeholder="如 http://127.0.0.1:7890" />
    <div class="tmdb-stat-box" id="tmdbStatsBox">正在读取缓存统计...</div>
    <div id="tmdbModalMsg" class="msg" style="margin:12px 0 0"></div>
    <div class="modal-actions" style="flex-wrap:wrap">
      <button type="button" id="tmdbTestBtn" onclick="testTmdbSettings()">测试连接</button>
      <button type="button" id="tmdbSyncBtn" onclick="syncTmdbNow()">补全海报</button>
      <button type="button" id="tmdbResolveBtn" onclick="resolveUnmatchedNow(false, false)">识别未归整</button>
      <button type="button" id="tmdbRetryNotFoundBtn" onclick="resolveUnmatchedNow(false, true)">重跑未命中</button>
      <span style="flex:1"></span>
      <button type="button" onclick="closeTmdbModal()">关闭</button>
      <button class="primary" type="submit" id="tmdbSaveBtn">保存设置</button>
    </div>
  </form>
</div>

<!-- Media Detail Modal (Editorial Split Style) -->
<div class="modal-bg" id="mediaDetailModal" onclick="if(event.target===this)closeMediaDetail()">
  <div class="modal modal-lg" role="dialog" aria-modal="true" aria-label="影视详情">
    <div class="modal-body" id="mdBody">
      <div style="padding:28px" class="sub">正在加载影视详情...</div>
    </div>
  </div>
</div>

<!-- Node Detail Modal -->
<div class="modal-bg" id="nodeDetailModal" onclick="if(event.target===this)closeNodeDetail()">
  <div class="modal modal-lg" role="dialog" aria-modal="true" aria-labelledby="ndTitle">
    <div class="modal-hd">
      <div class="modal-hd-title">
        <span id="ndDot" class="dot tight"></span>
        <h2 id="ndTitle">节点详情</h2>
        <span id="ndStatus" class="pill"></span>
        <span id="ndId" class="sub mono"></span>
      </div>
      <div class="row-actions">
        <button type="button" class="sm" id="ndRefreshBtn" onclick="reloadNodeDetail()">刷新</button>
        <button type="button" class="sm" onclick="closeNodeDetail()">关闭</button>
      </div>
    </div>
    <div class="modal-body padded" id="ndBody">正在加载节点详情...</div>
  </div>
</div>

<script>
let currentTab = 'resources';
let cache = { overview: null, nodes: [], invites: [], audits: [] };
let detailState = { nodeId: '', tab: 'assisted', data: null, loading: false, error: '' };
let resState = {
  view: 'wall',
  mediaType: 'all',
  q: '',
  onlineOnly: false,
  sort: 'updated',
  page: 1,
  pageSize: 24,
  loading: false,
  error: '',
  wallItems: [],
  wallTotal: 0,
  listItems: [],
  listTotal: 0,
  unmatchedCount: 0,
  posterBaseUrl: 'https://image.tmdb.org/t/p/w342',
  tmdbConfigured: false,
  pendingMetadata: 0,
  resolverRunning: false,
  autoPollCount: 0,
  autoPollTimer: null,
  seq: 0,
};
let mediaDetailState = {
  mediaType: '',
  tmdbId: 0,
  season: null,
  data: null,
  loading: false,
  error: '',
};

function showMsg(text, ok) {
  const el = document.getElementById('msg');
  el.textContent = text;
  el.className = 'msg show ' + (ok ? 'ok' : 'err');
}
function hideMsg() {
  const el = document.getElementById('msg');
  el.className = 'msg';
}
async function api(path, opts = {}) {
  const res = await fetch(path, {
    credentials: 'same-origin',
    ...opts,
    headers: { 'Content-Type': 'application/json', ...(opts.headers || {}) },
  });
  if (res.status === 401) {
    window.location.reload();
    throw new Error('登录已失效，请重新登录');
  }
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}
function switchTab(t) {
  currentTab = t;
  document.querySelectorAll('.nav-link').forEach(el => el.classList.toggle('active', el.dataset.tab === t));
  if (t === 'resources') {
    resState.autoPollCount = 0;
    loadResourcesTab();
  } else {
    clearWallAutoPoll();
    render();
  }
}
function clearWallAutoPoll() {
  if (resState.autoPollTimer) {
    clearTimeout(resState.autoPollTimer);
    resState.autoPollTimer = null;
  }
}
async function refreshAll() {
  try {
    const [me, ov, nodes, invites, audits] = await Promise.all([
      api('/hexpool/admin/api/me'),
      api('/hexpool/admin/api/overview'),
      api('/hexpool/admin/api/nodes'),
      api('/hexpool/admin/api/invites'),
      api('/hexpool/admin/api/audits?limit=50'),
    ]);
    document.getElementById('userTag').textContent = me.username || 'admin';
    cache = { overview: ov, nodes: nodes.items || [], invites: invites.items || [], audits: audits.items || [] };
    const onlineNodes = Number(ov.online_nodes || 0);
    const approvedNodes = Number(ov.approved_nodes || 0);
    document.getElementById('mTitles').textContent = ov.total_titles ?? 0;
    document.getElementById('mRes').textContent = ov.total_resources ?? 0;
    document.getElementById('mNodes').textContent = onlineNodes + ' / ' + approvedNodes;
    document.getElementById('mHolders').textContent = ov.total_holders ?? 0;
    const onlineDot = document.getElementById('stripOnlineDot');
    if (onlineDot) onlineDot.className = 'dot tight ' + (onlineNodes > 0 ? 'on' : '');

    const unmatched = Number(ov.unmatched_resources || 0);
    resState.unmatchedCount = unmatched;
    const uChip = document.getElementById('mUnmatchedChip');
    document.getElementById('mUnmatched').textContent = unmatched;
    if (uChip) uChip.style.display = unmatched > 0 ? '' : 'none';

    const pending = Number(ov.pending_nodes || 0);
    const pChip = document.getElementById('mPendingChip');
    const pNav = document.getElementById('navPendingBadge');
    document.getElementById('mPending').textContent = pending;
    if (pChip) pChip.style.display = pending > 0 ? '' : 'none';
    if (pNav) {
      pNav.textContent = pending;
      pNav.style.display = pending > 0 ? '' : 'none';
    }

    hideMsg();
    if (currentTab === 'resources') {
      await loadResourcesTab();
    } else {
      render();
    }
  } catch (e) {
    showMsg('加载失败: ' + e.message, false);
  }
}

async function loadResourcesTab(silent) {
  clearWallAutoPoll();
  const seq = ++resState.seq;
  if (!silent) {
    resState.loading = true;
    resState.error = '';
    if (currentTab === 'resources') render();
  }
  try {
    const useListMode = resState.view === 'list' || resState.mediaType === 'unmatched';
    const params = new URLSearchParams();
    if (resState.q.trim()) params.set('q', resState.q.trim());
    if (resState.onlineOnly) params.set('online_only', 'true');
    params.set('page', String(resState.page));

    if (useListMode) {
      params.set('page_size', '50');
      if (resState.mediaType === 'unmatched') {
        params.set('unmatched_only', 'true');
      } else if (resState.mediaType === 'movie' || resState.mediaType === 'tv') {
        params.set('media_type', resState.mediaType);
      }
      const data = await api('/hexpool/admin/api/resources?' + params.toString());
      if (seq !== resState.seq) return;
      resState.listItems = data.items || [];
      resState.listTotal = Number(data.total || 0);
      resState.loading = false;
      if (currentTab === 'resources') render();
      return;
    }

    params.set('page_size', String(resState.pageSize));
    if (resState.mediaType === 'movie' || resState.mediaType === 'tv') {
      params.set('media_type', resState.mediaType);
    }
    params.set('sort', resState.sort || 'updated');
    const data = await api('/hexpool/admin/api/media-wall?' + params.toString());
    if (seq !== resState.seq) return;
    resState.wallItems = data.items || [];
    resState.wallTotal = Number(data.total || 0);
    resState.unmatchedCount = Number(data.unmatched_count || 0);
    if (data.poster_base_url) resState.posterBaseUrl = data.poster_base_url;
    resState.tmdbConfigured = Boolean(data.tmdb_configured);
    resState.pendingMetadata = Number(data.pending_metadata_count || 0);
    resState.resolverRunning = Boolean(data.resolver_running);
    resState.loading = false;
    if (currentTab === 'resources') render();

    if (currentTab === 'resources' && resState.tmdbConfigured && resState.pendingMetadata > 0 && resState.autoPollCount < 3) {
      resState.autoPollCount++;
      resState.autoPollTimer = setTimeout(() => {
        if (currentTab === 'resources' && resState.view === 'wall' && resState.mediaType !== 'unmatched') {
          loadResourcesTab(true);
        }
      }, 2500);
    }
  } catch (e) {
    if (seq !== resState.seq) return;
    resState.loading = false;
    resState.error = e.message || '加载资源失败';
    if (currentTab === 'resources') render();
  }
}

function submitResSearch() {
  const el = document.getElementById('resSearchInput');
  resState.q = el ? el.value.trim() : '';
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function openUnmatchedFromStrip() {
  resState.mediaType = 'unmatched';
  resState.page = 1;
  if (currentTab !== 'resources') {
    currentTab = 'resources';
    document.querySelectorAll('.nav-link').forEach(x => x.classList.toggle('active', x.dataset.tab === 'resources'));
  }
  loadResourcesTab();
}
function setResView(v) {
  if (v === 'wall' && resState.mediaType === 'unmatched') {
    resState.mediaType = 'all';
  }
  resState.view = v;
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function setResMediaType(mt) {
  resState.mediaType = mt;
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function setResOnlineOnly(checked) {
  resState.onlineOnly = Boolean(checked);
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function setResSort(val) {
  resState.sort = val || 'updated';
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function clearResSearch() {
  resState.q = '';
  resState.page = 1;
  resState.autoPollCount = 0;
  loadResourcesTab();
}
function goResPage(p) {
  if (p < 1) return;
  resState.page = p;
  resState.autoPollCount = 0;
  loadResourcesTab();
}

async function nodeAction(nodeId, action) {
  try {
    await api('/hexpool/admin/api/nodes/' + encodeURIComponent(nodeId) + '/' + action, { method: 'POST' });
    showMsg('节点 ' + nodeId + ' 操作成功: ' + action, true);
    await refreshAll();
  } catch (e) { showMsg(e.message, false); }
}
async function deleteNode(nodeId) {
  const n = cache.nodes.find(x => x.node_id === nodeId);
  const label = n ? (n.node_name + ' (' + nodeId + ')') : nodeId;
  if (!window.confirm('确认永久删除节点 ' + label + '？\n此操作不可恢复，同时会清理该节点的持仓记录。')) {
    return;
  }
  try {
    const res = await api('/hexpool/admin/api/nodes/' + encodeURIComponent(nodeId), { method: 'DELETE' });
    if (detailState.nodeId === nodeId) closeNodeDetail();
    showMsg('已删除节点 ' + nodeId + (res.removed_holders ? ('（清理持仓 ' + res.removed_holders + ' 条）') : ''), true);
    await refreshAll();
  } catch (e) { showMsg(e.message, false); }
}
async function checkNodesNow() {
  const btn = document.getElementById('checkNodesBtn');
  if (btn) { btn.disabled = true; btn.textContent = '检测中...'; }
  try {
    const res = await api('/hexpool/admin/api/nodes/check', { method: 'POST' });
    await refreshAll();
    showMsg('在线检测完成：共检测 ' + (res.checked || 0) + ' 个连接，在线 ' + (res.online || 0) + '，离线清理 ' + (res.disconnected || 0), true);
  } catch (e) {
    showMsg('在线检测失败: ' + e.message, false);
    if (btn) { btn.disabled = false; btn.textContent = '立即检测在线'; }
  }
}
async function createInvite() {
  const note = document.getElementById('invNote').value.trim();
  const maxUses = parseInt(document.getElementById('invUses').value || '1', 10);
  try {
    const res = await api('/hexpool/admin/api/invites', { method: 'POST', body: JSON.stringify({ note, max_uses: maxUses }) });
    showMsg('已生成邀请码: ' + res.code, true);
    await refreshAll();
  } catch (e) { showMsg(e.message, false); }
}
async function revokeInvite(code) {
  try {
    await api('/hexpool/admin/api/invites/' + encodeURIComponent(code), { method: 'DELETE' });
    showMsg('已吊销邀请码: ' + code, true);
    await refreshAll();
  } catch (e) { showMsg(e.message, false); }
}
async function logout() {
  await fetch('/hexpool/admin/api/logout', { method: 'POST', credentials: 'same-origin' }).catch(() => {});
  window.location.reload();
}
function openPwdModal() { document.getElementById('pwdModal').className = 'modal-bg show'; }
function closePwdModal() {
  document.getElementById('pwdModal').className = 'modal-bg';
  document.getElementById('pwdForm').reset();
}
document.getElementById('pwdForm').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  const oldPassword = document.getElementById('oldPwd').value;
  const newPassword = document.getElementById('newPwd').value;
  const newPassword2 = document.getElementById('newPwd2').value;
  if (newPassword !== newPassword2) {
    showMsg('两次输入的新密码不一致', false);
    return;
  }
  try {
    await api('/hexpool/admin/api/password', {
      method: 'POST',
      body: JSON.stringify({ old_password: oldPassword, new_password: newPassword }),
    });
    closePwdModal();
    showMsg('管理员密码已更新，其他终端旧会话已失效', true);
  } catch (e) {
    showMsg('修改密码失败: ' + e.message, false);
  }
});

/* ---- TMDB Settings Modal ---- */
function showTmdbModalMsg(text, ok) {
  const el = document.getElementById('tmdbModalMsg');
  if (!text) {
    el.className = 'msg';
    el.textContent = '';
    return;
  }
  el.textContent = text;
  el.className = 'msg show ' + (ok ? 'ok' : 'err');
}
function renderTmdbStats(s) {
  const box = document.getElementById('tmdbStatsBox');
  if (!box || !s) return;
  const parts = [
    '<span>池内影视：<strong>' + Number(s.total_titles || 0).toLocaleString('zh-CN') + '</strong> 部</span>',
    '<span>已缓存海报：<strong>' + Number(s.cached_ok || 0).toLocaleString('zh-CN') + '</strong></span>',
    '<span>待补全：<strong>' + Number(s.pending_count || 0).toLocaleString('zh-CN') + '</strong></span>',
  ];
  if (s.cached_error) parts.push('<span>海报报错：<strong>' + Number(s.cached_error).toLocaleString('zh-CN') + '</strong></span>');
  if (s.cached_not_found) parts.push('<span>未找到：<strong>' + Number(s.cached_not_found).toLocaleString('zh-CN') + '</strong></span>');
  if (s.queue_len) parts.push('<span>海报队列：<strong>' + Number(s.queue_len).toLocaleString('zh-CN') + '</strong></span>');
  if (s.unmatched_files || s.resolver_matched || s.resolver_not_found || s.resolver_running) {
    parts.push('<span>未识别文件：<strong>' + Number(s.unmatched_files || 0).toLocaleString('zh-CN') + '</strong>（' + Number(s.unmatched_titles || 0).toLocaleString('zh-CN') + ' 部片名）</span>');
    if (s.resolver_matched) parts.push('<span>已反查归整：<strong>' + Number(s.resolver_matched).toLocaleString('zh-CN') + '</strong> 部</span>');
    if (s.resolver_not_found) parts.push('<span>未命中缓存：<strong>' + Number(s.resolver_not_found).toLocaleString('zh-CN') + '</strong> 部</span>');
    if (s.resolver_running) parts.push('<span>识别状态：<strong style="color:var(--ok)">后台运行中</strong></span>');
  }
  box.innerHTML = parts.join('');
}
async function openTmdbModal() {
  document.getElementById('tmdbModal').className = 'modal-bg show';
  showTmdbModalMsg('', true);
  document.getElementById('tmdbApiKey').value = '';
  document.getElementById('tmdbClearKey').checked = false;
  try {
    const s = await api('/hexpool/admin/api/settings/tmdb');
    document.getElementById('tmdbApiKey').placeholder = s.api_key_set
      ? ('已配置: ' + s.api_key_masked + '（留空保持不变）')
      : '输入 TMDB API Key 或 Read Access Token';
    document.getElementById('tmdbApiBase').value = s.api_base || '';
    document.getElementById('tmdbImageBase').value = s.image_base || '';
    document.getElementById('tmdbProxy').value = s.proxy || '';
    renderTmdbStats(s);
  } catch (e) {
    showTmdbModalMsg('加载设置失败: ' + e.message, false);
  }
}
function closeTmdbModal() {
  document.getElementById('tmdbModal').className = 'modal-bg';
}
document.getElementById('tmdbForm').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  const btn = document.getElementById('tmdbSaveBtn');
  btn.disabled = true;
  showTmdbModalMsg('', true);
  try {
    const payload = {
      api_key: document.getElementById('tmdbApiKey').value.trim(),
      clear_api_key: document.getElementById('tmdbClearKey').checked,
      api_base: document.getElementById('tmdbApiBase').value.trim(),
      image_base: document.getElementById('tmdbImageBase').value.trim(),
      proxy: document.getElementById('tmdbProxy').value.trim(),
    };
    const res = await api('/hexpool/admin/api/settings/tmdb', {
      method: 'PUT',
      body: JSON.stringify(payload),
    });
    const s = res.settings;
    if (s) {
      document.getElementById('tmdbApiKey').value = '';
      document.getElementById('tmdbClearKey').checked = false;
      document.getElementById('tmdbApiKey').placeholder = s.api_key_set
        ? ('已配置: ' + s.api_key_masked + '（留空保持不变）')
        : '输入 TMDB API Key 或 Read Access Token';
      renderTmdbStats(s);
    }
    const extra = res.queued > 0 ? ('，已加入后台补全 ' + res.queued + ' 部海报') : '';
    showTmdbModalMsg((res.message || '保存成功') + extra, true);
    showMsg('TMDB 设置已保存' + extra, true);
    if (currentTab === 'resources') {
      resState.autoPollCount = 0;
      loadResourcesTab();
    }
  } catch (e) {
    showTmdbModalMsg('保存失败: ' + e.message, false);
  } finally {
    btn.disabled = false;
  }
});
async function testTmdbSettings() {
  const btn = document.getElementById('tmdbTestBtn');
  btn.disabled = true;
  btn.textContent = '测试中...';
  showTmdbModalMsg('', true);
  try {
    const res = await api('/hexpool/admin/api/settings/tmdb/test', {
      method: 'POST',
      body: JSON.stringify({
        api_key: document.getElementById('tmdbApiKey').value.trim(),
        api_base: document.getElementById('tmdbApiBase').value.trim(),
        proxy: document.getElementById('tmdbProxy').value.trim(),
      }),
    });
    showTmdbModalMsg(res.message || 'TMDB 连接成功', true);
  } catch (e) {
    showTmdbModalMsg(e.message || '连接失败', false);
  } finally {
    btn.disabled = false;
    btn.textContent = '测试连接';
  }
}
async function syncTmdbNow() {
  const btn = document.getElementById('tmdbSyncBtn');
  btn.disabled = true;
  btn.textContent = '提交中...';
  showTmdbModalMsg('', true);
  try {
    const res = await api('/hexpool/admin/api/tmdb/sync', {
      method: 'POST',
      body: JSON.stringify({ force: false }),
    });
    if (res.settings) renderTmdbStats(res.settings);
    showTmdbModalMsg(res.message || '已触发后台补全', true);
    if (currentTab === 'resources') {
      resState.autoPollCount = 0;
      loadResourcesTab();
    }
  } catch (e) {
    showTmdbModalMsg(e.message || '触发补全失败', false);
  } finally {
    btn.disabled = false;
    btn.textContent = '补全海报';
  }
}
async function resolveUnmatchedNow(fromBanner, retryNotFound) {
  const isRetry = Boolean(retryNotFound);
  const btnId = fromBanner ? 'bannerResolveBtn' : (isRetry ? 'tmdbRetryNotFoundBtn' : 'tmdbResolveBtn');
  const btn = document.getElementById(btnId);
  if (btn) {
    btn.disabled = true;
    btn.textContent = isRetry ? '重跑中...' : '识别中...';
  }
  if (!fromBanner) showTmdbModalMsg('', true);
  try {
    const res = await api('/hexpool/admin/api/tmdb/resolve-unmatched', {
      method: 'POST',
      body: JSON.stringify({ retry_errors: true, retry_not_found: isRetry }),
    });
    if (res.settings) {
      renderTmdbStats(res.settings);
      resState.unmatchedCount = Number(res.settings.unmatched_files || 0);
      resState.resolverRunning = Boolean(res.settings.resolver_running);
    }
    const text = res.message || '已触发后台识别未归整片源';
    if (!fromBanner) showTmdbModalMsg(text, true);
    showMsg(text, true);
    await refreshAll();
  } catch (e) {
    const errText = e.message || '触发识别失败';
    if (!fromBanner) showTmdbModalMsg(errText, false);
    showMsg(errText, false);
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = fromBanner ? '启动后台识别 TMDB' : (isRetry ? '重跑未命中' : '识别未归整');
    }
  }
}

/* ---- Helpers ---- */
function esc(s) { return String(s ?? '').replace(/[&<>"']/g, m => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m])); }
function fmtBytes(n) {
  if (!n) return '0 B';
  const u = ['B','KB','MB','GB','TB']; let i = 0; let v = Number(n);
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return v.toFixed(i ? 2 : 0) + ' ' + u[i];
}
function fmtDateTime(iso) {
  if (!iso) return '-';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '-';
  const p = v => String(v).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
}
function fmtRelativeTime(iso) {
  if (!iso) return '-';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '-';
  const diff = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
  if (diff < 60) return '刚刚';
  if (diff < 3600) return Math.floor(diff / 60) + ' 分钟前';
  if (diff < 86400) return Math.floor(diff / 3600) + ' 小时前';
  return Math.floor(diff / 86400) + ' 天前';
}
function fmtInterval(sec) {
  if (!sec || sec <= 0) return '已关闭';
  if (sec % 3600 === 0) return '每 ' + (sec / 3600) + ' 小时';
  if (sec % 60 === 0) return '每 ' + (sec / 60) + ' 分钟';
  return '每 ' + sec + ' 秒';
}
function copySha1(sha) {
  if (!sha) return;
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(sha).then(() => showMsg('已复制 SHA1: ' + sha, true)).catch(() => showMsg('SHA1: ' + sha, true));
  } else {
    showMsg('SHA1: ' + sha, true);
  }
}
function buildPosterUrl(base, path) {
  if (!path) return '';
  const cleanBase = String(base || 'https://image.tmdb.org/t/p/w342').replace(/\/+$/, '');
  const cleanPath = String(path).startsWith('/') ? String(path) : ('/' + String(path));
  return cleanBase + cleanPath;
}
function renderPosterFallbackHTML(mediaType, title, tmdbId) {
  const isTv = mediaType === 'tv';
  return '<div class="poster-fallback">' +
    '<svg class="poster-fallback-hex" viewBox="0 0 36 36" fill="none" aria-hidden="true">' +
      '<polygon points="18,2 32,10 32,26 18,34 4,26 4,10" stroke="#c85a32" stroke-width="1.6" fill="#c85a32" fill-opacity="0.08"/>' +
      '<polygon points="18,10 25,14 25,22 18,26 11,22 11,14" stroke="#c85a32" stroke-width="1.2" fill="none"/>' +
    '</svg>' +
    '<span class="poster-fallback-badge">' + (isTv ? 'TV SERIES' : 'MOVIE') + '</span>' +
    '<div class="poster-fallback-title">' + esc(title || ('TMDB #' + tmdbId)) + '</div>' +
    (tmdbId ? '<div class="poster-fallback-id mono">TMDB #' + esc(tmdbId) + '</div>' : '') +
  '</div>';
}
function renderLastSeen(n) {
  const exact = n.last_seen_at ? fmtDateTime(n.last_seen_at) : '';
  if (n.online) {
    return '<span class="online-text">当前在线</span>' + (exact ? '<div class="sub mono" title="最近确认在线: ' + esc(exact) + '">' + esc(exact) + '</div>' : '');
  }
  if (!n.last_seen_at) {
    return '<span class="sub">从未在线</span>';
  }
  return '<span title="' + esc(exact) + '">' + esc(fmtRelativeTime(n.last_seen_at)) + '</span><div class="sub mono">' + esc(exact) + '</div>';
}
function renderUploadedStats(n) {
  const cnt = Number(n.uploaded_count || 0);
  const bytes = Number(n.uploaded_bytes || 0);
  if (cnt <= 0) {
    return '<span class="sub">0 个</span>';
  }
  const meta = [fmtBytes(bytes)];
  let titleAttr = '';
  if (n.last_uploaded_at) {
    meta.push('最近 ' + fmtRelativeTime(n.last_uploaded_at));
    titleAttr = ' title="最近上传: ' + esc(fmtDateTime(n.last_uploaded_at)) + '"';
  }
  return '<strong' + titleAttr + '>' + cnt.toLocaleString('zh-CN') + ' 个</strong><div class="sub mono"' + titleAttr + '>' + esc(meta.join(' · ')) + '</div>';
}
function fmtTmdbEpisode(r) {
  if (!r || !r.tmdb_id) return '';
  return 'TMDB ' + r.tmdb_id + (r.season ? (' S' + String(r.season).padStart(2,'0') + 'E' + String(r.episode).padStart(2,'0')) : '');
}
function renderAuditResource(a) {
  const title = a.tmdb_title || a.file_name || '';
  const ep = fmtTmdbEpisode(a);
  const meta = [];
  if (ep) meta.push(ep);
  if (a.file_size) meta.push(fmtBytes(a.file_size));
  if (a.sha1) meta.push(String(a.sha1).slice(0, 12) + '…');
  if (!title) {
    return '<span class="mono">' + esc(a.sha1 || '-') + '</span>';
  }
  const subName = (a.tmdb_title && a.file_name && a.tmdb_title !== a.file_name) ? ('<div class="sub mono">' + esc(a.file_name) + '</div>') : '';
  return '<strong>' + esc(title) + '</strong>' + subName + '<div class="sub mono">' + esc(meta.join(' · ')) + '</div>';
}
function renderPeerNode(nodeId, nodeName) {
  if (!nodeId) return '<span class="sub">-</span>';
  const label = nodeName || nodeId;
  return '<button type="button" class="link-btn" onclick="openNodeDetail(\'' + esc(nodeId) + '\')"><strong>' + esc(label) + '</strong></button>' +
    (nodeName ? '<div class="sub mono">' + esc(nodeId) + '</div>' : '');
}
function renderAuditRows(items, peerRole) {
  if (!items || !items.length) {
    return '<tr><td colspan="5" class="sub">暂无记录</td></tr>';
  }
  return items.map(a => {
    const peerCell = peerRole === 'requester'
      ? renderPeerNode(a.requester_node_id, a.requester_node_name)
      : renderPeerNode(a.holder_node_id, a.holder_node_name);
    const exact = fmtDateTime(a.created_at);
    return '<tr>' +
      '<td title="' + esc(exact) + '"><div>' + esc(fmtRelativeTime(a.created_at)) + '</div><div class="sub mono">' + esc(exact) + '</div></td>' +
      '<td>' + peerCell + '</td>' +
      '<td>' + renderAuditResource(a) + '</td>' +
      '<td><span class="pill ' + esc(a.status) + '">' + esc(a.status) + (a.error_code ? (' · ' + esc(a.error_code)) : '') + '</span></td>' +
      '<td class="mono">' + (a.latency_ms || 0) + ' ms</td>' +
    '</tr>';
  }).join('');
}

/* ---- Media Detail Modal (Editorial Split Layout) ---- */
function renderVersionCard(f) {
  const badges = [];
  if (f.quality) badges.push('<span class="pill accent">' + esc(f.quality) + '</span>');
  if (f.source) badges.push('<span class="pill muted">' + esc(f.source) + '</span>');
  if (f.video_codec) badges.push('<span class="pill muted">' + esc(f.video_codec) + '</span>');
  badges.push('<span class="pill ' + (f.online_holders_count > 0 ? 'ok' : 'muted') + '">在线 ' + (f.online_holders_count || 0) + ' / ' + (f.total_holders_count || 0) + ' 节点</span>');
  badges.push('<span class="sub mono">' + fmtBytes(f.file_size) + '</span>');
  if (f.updated_at) {
    badges.push('<span class="sub" title="' + esc(fmtDateTime(f.updated_at)) + '">更新于 ' + esc(fmtRelativeTime(f.updated_at)) + '</span>');
  }
  const holders = (f.holders || []).map(h =>
    '<button type="button" class="holder-chip" title="点击查看节点详情 · 上传于 ' + esc(fmtDateTime(h.uploaded_at)) + '" onclick="openNodeDetail(\'' + esc(h.node_id) + '\',\'resources\')">' +
      '<span class="dot tight ' + (h.online ? 'on' : '') + '"></span>' +
      '<span>' + esc(h.node_name || h.node_id) + '</span>' +
    '</button>'
  ).join('');
  return '<div class="ver-item ' + (f.online_holders_count > 0 ? 'is-online' : '') + '">' +
    '<div class="ver-top">' +
      '<div style="min-width:0;flex:1">' +
        '<div class="ver-name">' + esc(f.file_name) + '</div>' +
        '<div class="ver-badges">' + badges.join('') + '</div>' +
      '</div>' +
      '<div class="row-actions">' +
        '<button type="button" class="sm ghost mono" title="点击复制完整 SHA1: ' + esc(f.sha1) + '" onclick="copySha1(\'' + esc(f.sha1) + '\')">' + esc(String(f.sha1 || '').slice(0, 10)) + '… 复制 SHA1</button>' +
      '</div>' +
    '</div>' +
    '<div class="holders-row"><span class="sub">持有节点：</span>' + (holders || '<span class="sub">暂无节点</span>') + '</div>' +
  '</div>';
}
function renderMediaDetailModal() {
  const modal = document.getElementById('mediaDetailModal');
  const body = document.getElementById('mdBody');
  if (!mediaDetailState.tmdbId) {
    modal.className = 'modal-bg';
    return;
  }
  modal.className = 'modal-bg show';
  if (mediaDetailState.loading && !mediaDetailState.data) {
    body.innerHTML =
      '<div class="modal-hd">' +
        '<div><h2>正在加载影视详情...</h2><div class="sub mono">TMDB #' + esc(mediaDetailState.tmdbId) + '</div></div>' +
        '<button type="button" class="sm" onclick="closeMediaDetail()">关闭</button>' +
      '</div>' +
      '<div style="padding:36px;text-align:center" class="sub">正在拉取该作品的版本与持有人明细...</div>';
    return;
  }
  if (mediaDetailState.error) {
    body.innerHTML =
      '<div class="modal-hd"><h2>加载失败</h2><button type="button" class="sm" onclick="closeMediaDetail()">关闭</button></div>' +
      '<div style="padding:24px"><div class="msg show err">' + esc(mediaDetailState.error) + '</div></div>';
    return;
  }
  const d = mediaDetailState.data;
  if (!d || !d.media) {
    body.innerHTML = '<div style="padding:24px" class="sub">暂无数据</div>';
    return;
  }
  const m = d.media;
  const isTv = m.media_type === 'tv';
  const posterUrl = buildPosterUrl(d.poster_base_url, m.poster_path);
  const posterHtml = posterUrl
    ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(m.title) + '" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id) + '</div>')
    : renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id);

  const tmdbHref = 'https://www.themoviedb.org/' + (isTv ? 'tv/' : 'movie/') + m.tmdb_id;
  const origPart = (m.original_title && m.original_title !== m.title) ? ('<span>' + esc(m.original_title) + '</span><span>·</span>') : '';
  const ratingChip = Number(m.vote_average) > 0
    ? '<span class="pill accent">★ ' + Number(m.vote_average).toFixed(1) + '</span>'
    : '<span class="pill muted">暂无评分</span>';
  const onlineChip = m.online_holders > 0
    ? '<span class="pill ok"><span class="dot on tight"></span>在线 ' + m.online_holders + ' / ' + (m.total_holders || 0) + ' 节点</span>'
    : '<span class="pill muted"><span class="dot tight"></span>离线 · ' + (m.total_holders || 0) + ' 节点</span>';
  const qualChips = (m.qualities || []).map(q => '<span class="pill muted">' + esc(q) + '</span>').join('');
  const overviewText = m.overview
    ? esc(m.overview)
    : (!d.tmdb_configured ? '尚未配置 TMDB API Key，配置后可自动拉取中文简介、高清海报与评分。' : '暂无 TMDB 中文简介。');

  const countSummary = isTv
    ? ((m.season_count || 0) + ' 季 · ' + (m.episode_count || 0) + ' 集')
    : ((m.file_count || 0) + ' 个版本');

  let contentHtml = '';
  if (isTv && d.seasons && d.seasons.length > 0) {
    let activeSeason = mediaDetailState.season;
    const validSeasons = d.seasons.map(s => s.season);
    if (activeSeason === null || !validSeasons.includes(activeSeason)) {
      activeSeason = d.seasons[0].season;
      mediaDetailState.season = activeSeason;
    }
    const seasonTabs = d.seasons.map(s => {
      const label = s.season > 0 ? ('第 ' + s.season + ' 季') : '未标季集';
      return '<div class="season-tab ' + (s.season === activeSeason ? 'active' : '') + '" onclick="selectMediaSeason(' + s.season + ')">' +
        esc(label) + ' <span class="sub">(' + s.episode_count + '集 · ' + s.file_count + '文件)</span></div>';
    }).join('');
    const curSeasonObj = d.seasons.find(s => s.season === activeSeason) || d.seasons[0];
    const epHtml = (curSeasonObj.episodes || []).map(ep => {
      const epLabel = curSeasonObj.season > 0
        ? ('S' + String(curSeasonObj.season).padStart(2, '0') + (ep.episode > 0 ? ('E' + String(ep.episode).padStart(2, '0')) : ' · 未标集号'))
        : (ep.episode > 0 ? ('第 ' + ep.episode + ' 集') : '未标季集文件');
      const multiBadge = ep.file_count > 1
        ? '<span class="pill warn">' + ep.file_count + ' 个不同版本</span>'
        : '<span class="pill muted">1 个版本</span>';
      return '<div class="ep-card">' +
        '<div class="ep-hd">' +
          '<div style="display:flex;align-items:center;gap:8px;flex-wrap:wrap">' +
            '<span class="ep-code mono">' + esc(epLabel) + '</span>' +
            multiBadge +
            '<span class="pill ' + (ep.online_files > 0 ? 'ok' : 'muted') + '">在线可用 ' + ep.online_files + ' / ' + ep.file_count + '</span>' +
          '</div>' +
          '<span class="sub">参与节点 ' + ep.total_holders + ' 个 · 单文件最高在线 ' + ep.max_online_holders + '</span>' +
        '</div>' +
        '<div class="ep-body">' + (ep.files || []).map(renderVersionCard).join('') + '</div>' +
      '</div>';
    }).join('');
    contentHtml =
      '<div class="md-section-hd"><h3>剧集季 / 集明细（展开可见同集多版本与持有节点）</h3></div>' +
      '<div class="season-tabs">' + seasonTabs + '</div>' +
      epHtml;
  } else {
    const files = d.files || [];
    contentHtml =
      '<div class="md-section-hd"><h3>片源版本列表（按唯一 SHA1 归整，共 ' + files.length + ' 个版本）</h3></div>' +
      '<div class="ver-list">' + (files.map(renderVersionCard).join('') || '<div class="sub">暂无文件</div>') + '</div>';
  }

  body.innerHTML =
    '<div class="md-head">' +
      '<div class="md-poster-frame"><div class="md-poster">' + posterHtml + '</div></div>' +
      '<div class="md-info">' +
        '<div class="md-title-row">' +
          '<div>' +
            '<h2 class="md-title">' + esc(m.title) + (m.year ? ('<span class="md-year">(' + m.year + ')</span>') : '') + '</h2>' +
            '<div class="md-subline">' +
              '<span class="gallery-stamp">' + (isTv ? '剧集 TV' : '电影 MOVIE') + '</span>' +
              origPart +
              '<a class="md-tmdb-link mono" href="' + esc(tmdbHref) + '" target="_blank" rel="noopener noreferrer">TMDB #' + m.tmdb_id + ' ↗</a>' +
            '</div>' +
          '</div>' +
          '<div class="row-actions">' +
            '<button type="button" class="sm" id="mdRefreshBtn" onclick="reloadMediaDetail()">刷新</button>' +
            '<button type="button" class="sm" onclick="closeMediaDetail()">关闭</button>' +
          '</div>' +
        '</div>' +
        '<div class="md-chips">' + ratingChip + onlineChip + qualChips + '</div>' +
        '<p class="md-overview">' + overviewText + '</p>' +
        '<div class="md-stats">' +
          '<div class="md-stat-box"><div class="k">归整片源</div><div class="v">' + esc(countSummary) + '</div></div>' +
          '<div class="md-stat-box"><div class="k">在线可用文件</div><div class="v">' + (m.online_files || 0) + ' / ' + (m.file_count || 0) + '</div></div>' +
          '<div class="md-stat-box"><div class="k">累计体积</div><div class="v">' + fmtBytes(m.total_size || 0) + '</div></div>' +
          '<div class="md-stat-box"><div class="k">持有节点</div><div class="v">' + (m.online_holders || 0) + ' / ' + (m.total_holders || 0) + '</div></div>' +
        '</div>' +
      '</div>' +
    '</div>' +
    '<div class="md-body">' + contentHtml + '</div>';
}
function selectMediaSeason(sn) {
  mediaDetailState.season = sn;
  renderMediaDetailModal();
}
async function openMediaDetail(mediaType, tmdbId) {
  mediaDetailState = { mediaType, tmdbId: Number(tmdbId), season: null, data: null, loading: true, error: '' };
  renderMediaDetailModal();
  await reloadMediaDetail();
}
async function reloadMediaDetail() {
  if (!mediaDetailState.tmdbId) return;
  const targetType = mediaDetailState.mediaType;
  const targetId = mediaDetailState.tmdbId;
  mediaDetailState.loading = true;
  mediaDetailState.error = '';
  const btn = document.getElementById('mdRefreshBtn');
  if (btn) btn.disabled = true;
  try {
    const data = await api('/hexpool/admin/api/media-wall/' + encodeURIComponent(targetType) + '/' + encodeURIComponent(targetId));
    if (mediaDetailState.tmdbId !== targetId || mediaDetailState.mediaType !== targetType) return;
    mediaDetailState.data = data;
    mediaDetailState.loading = false;
    renderMediaDetailModal();
  } catch (e) {
    if (mediaDetailState.tmdbId !== targetId || mediaDetailState.mediaType !== targetType) return;
    mediaDetailState.loading = false;
    mediaDetailState.error = '加载影视详情失败: ' + e.message;
    renderMediaDetailModal();
  } finally {
    const b2 = document.getElementById('mdRefreshBtn');
    if (b2) b2.disabled = false;
  }
}
function closeMediaDetail() {
  mediaDetailState = { mediaType: '', tmdbId: 0, season: null, data: null, loading: false, error: '' };
  renderMediaDetailModal();
}

/* ---- Node Detail Modal ---- */
function renderNodeDetailModal() {
  const modal = document.getElementById('nodeDetailModal');
  const body = document.getElementById('ndBody');
  const titleEl = document.getElementById('ndTitle');
  const statusEl = document.getElementById('ndStatus');
  const dotEl = document.getElementById('ndDot');
  const idEl = document.getElementById('ndId');
  if (!detailState.nodeId) {
    modal.className = 'modal-bg';
    return;
  }
  modal.className = 'modal-bg show';
  const fallbackNode = cache.nodes.find(x => x.node_id === detailState.nodeId);
  const n = (detailState.data && detailState.data.node) || fallbackNode;
  titleEl.textContent = n ? n.node_name : detailState.nodeId;
  const metaParts = [detailState.nodeId];
  if (n && n.apply_ip) metaParts.push('IP ' + n.apply_ip);
  if (n && n.created_at) metaParts.push('创建于 ' + fmtDateTime(n.created_at));
  idEl.textContent = metaParts.join(' · ');
  dotEl.className = 'dot tight ' + (n && n.online ? 'on' : '');
  statusEl.className = 'pill ' + (n ? esc(n.status) : '');
  statusEl.textContent = n ? n.status : '';
  if (detailState.loading && !detailState.data) {
    body.innerHTML = '<div class="sub">正在加载节点明细...</div>';
    return;
  }
  if (detailState.error) {
    body.innerHTML = '<div class="msg show err">' + esc(detailState.error) + '</div>';
    return;
  }
  const d = detailState.data;
  if (!d || !d.node) {
    body.innerHTML = '<div class="sub">暂无节点详情</div>';
    return;
  }
  const node = d.node;
  const assisted = d.assisted || [];
  const requested = d.requested || [];
  const resources = d.resources || [];
  const assistedTotal = d.assisted_total ?? assisted.length;
  const requestedTotal = d.requested_total ?? requested.length;
  const uploadedTotal = d.uploaded_total ?? node.uploaded_count ?? resources.length;

  let tabContent = '';
  if (detailState.tab === 'assisted') {
    const hint = assistedTotal > assisted.length ? '<div class="sub" style="margin-bottom:8px">显示最近 ' + assisted.length + ' 条，共 ' + assistedTotal + ' 条协助记录</div>' : '';
    tabContent = hint + '<div class="table-wrap"><table><thead><tr><th>时间</th><th>请求方节点</th><th>协助资源</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + renderAuditRows(assisted, 'requester') + '</tbody></table></div>';
  } else if (detailState.tab === 'requested') {
    const hint = requestedTotal > requested.length ? '<div class="sub" style="margin-bottom:8px">显示最近 ' + requested.length + ' 条，共 ' + requestedTotal + ' 条请求记录</div>' : '';
    tabContent = hint + '<div class="table-wrap"><table><thead><tr><th>时间</th><th>协助节点</th><th>请求资源</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + renderAuditRows(requested, 'holder') + '</tbody></table></div>';
  } else {
    const hint = uploadedTotal > resources.length ? '<div class="sub" style="margin-bottom:8px">显示最近上传 ' + resources.length + ' 条，共 ' + uploadedTotal + ' 条资源</div>' : '';
    const rRows = resources.map(r => '<tr>' +
      '<td><strong>' + esc(r.tmdb_title || r.file_name || r.sha1) + '</strong>' + (r.file_name && r.tmdb_title && r.file_name !== r.tmdb_title ? '<div class="sub mono">' + esc(r.file_name) + '</div>' : '') + '</td>' +
      '<td>' + esc(fmtTmdbEpisode(r) || '-') + '</td>' +
      '<td>' + fmtBytes(r.file_size) + '</td>' +
      '<td title="' + esc(fmtDateTime(r.uploaded_at)) + '">' + esc(fmtRelativeTime(r.uploaded_at)) + '</td>' +
      '<td class="mono">' + esc(r.sha1).slice(0, 12) + '…</td>' +
    '</tr>').join('');
    tabContent = hint + '<div class="table-wrap"><table><thead><tr><th>资源名</th><th>TMDB / 集数</th><th>大小</th><th>上传时间</th><th>SHA1</th></tr></thead><tbody>' + (rRows || '<tr><td colspan="5" class="sub">该节点暂未上传资源</td></tr>') + '</tbody></table></div>';
  }

  body.innerHTML =
    '<div class="detail-stats">' +
      '<div class="detail-stat"><div class="k">已上传资源</div><div class="v">' + Number(node.uploaded_count || 0).toLocaleString('zh-CN') + ' 个</div><div class="sub mono">' + fmtBytes(node.uploaded_bytes || 0) + '</div></div>' +
      '<div class="detail-stat"><div class="k">协助算签（成功 / 失败）</div><div class="v">' + (node.assist_success_count || 0) + ' / ' + (node.assist_fail_count || 0) + '</div><div class="sub">审计记录 ' + assistedTotal + ' 条</div></div>' +
      '<div class="detail-stat"><div class="k">发起请求（成功 / 失败）</div><div class="v">' + (node.request_success_count || 0) + ' / ' + (node.request_fail_count || 0) + '</div><div class="sub">审计记录 ' + requestedTotal + ' 条</div></div>' +
      '<div class="detail-stat"><div class="k">最近在线</div><div class="v" style="font-size:14px">' + renderLastSeen(node) + '</div></div>' +
    '</div>' +
    '<div class="inner-tabs">' +
      '<div class="inner-tab ' + (detailState.tab === 'assisted' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'assisted\')">协助了什么 (' + assistedTotal + ')</div>' +
      '<div class="inner-tab ' + (detailState.tab === 'requested' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'requested\')">请求了什么 (' + requestedTotal + ')</div>' +
      '<div class="inner-tab ' + (detailState.tab === 'resources' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'resources\')">已上传资源 (' + uploadedTotal + ')</div>' +
    '</div>' +
    tabContent;
}
function switchNodeDetailTab(tab) {
  detailState.tab = tab;
  renderNodeDetailModal();
}
async function openNodeDetail(nodeId, defaultTab) {
  detailState = { nodeId, tab: defaultTab || detailState.tab || 'assisted', data: null, loading: true, error: '' };
  renderNodeDetailModal();
  await reloadNodeDetail();
}
async function reloadNodeDetail() {
  if (!detailState.nodeId) return;
  const targetId = detailState.nodeId;
  detailState.loading = true;
  detailState.error = '';
  const btn = document.getElementById('ndRefreshBtn');
  if (btn) btn.disabled = true;
  try {
    const data = await api('/hexpool/admin/api/nodes/' + encodeURIComponent(targetId) + '/detail?limit=50');
    if (detailState.nodeId !== targetId) return;
    detailState.data = data;
    detailState.loading = false;
    renderNodeDetailModal();
  } catch (e) {
    if (detailState.nodeId !== targetId) return;
    detailState.loading = false;
    detailState.error = '加载节点详情失败: ' + e.message;
    renderNodeDetailModal();
  } finally {
    if (btn) btn.disabled = false;
  }
}
function closeNodeDetail() {
  detailState = { nodeId: '', tab: 'assisted', data: null, loading: false, error: '' };
  renderNodeDetailModal();
}
document.addEventListener('keydown', (ev) => {
  if (ev.key !== 'Escape') return;
  if (document.getElementById('tmdbModal').classList.contains('show')) { closeTmdbModal(); return; }
  if (detailState.nodeId) { closeNodeDetail(); return; }
  if (mediaDetailState.tmdbId) { closeMediaDetail(); return; }
  if (document.getElementById('pwdModal').classList.contains('show')) { closePwdModal(); }
});

/* ---- Resources Tab Renderer (Editorial Gallery Poster Wall + File List) ---- */
function renderResourcesPanel() {
  const useListMode = resState.view === 'list' || resState.mediaType === 'unmatched';
  const unmatchedLabel = resState.unmatchedCount > 0 ? ('未识别 (' + resState.unmatchedCount + ')') : '未识别';
  const heading = useListMode
    ? (resState.mediaType === 'unmatched' ? '未识别 TMDB 文件' : '片库文件明细')
    : (resState.q ? ('片库检索：「' + resState.q + '」') : '共享片库画廊');
  const subtitle = useListMode
    ? (resState.mediaType === 'unmatched'
      ? '以下文件暂未携带 TMDB 编号，已按唯一 SHA1 去重列示；点击 SHA1 可快速复制。'
      : '按唯一 SHA1 展示池内所有去重文件，点击作品名可直接展开海报与多版本详情。')
    : '以策展陈列的方式归整多节点 4K / 1080P 片源，点击装裱海报即可展开版本与持有人明细。';
  const totalCountBadge = useListMode
    ? ('共 ' + Number(resState.listTotal || 0).toLocaleString('zh-CN') + ' 个文件')
    : ('共 ' + Number(resState.wallTotal || 0).toLocaleString('zh-CN') + ' 部作品');

  const introHtml =
    '<div class="gallery-intro">' +
      '<div><h1>' + esc(heading) + '</h1><p>' + esc(subtitle) + '</p></div>' +
      '<div class="intro-actions"><span class="pill accent">' + esc(totalCountBadge) + '</span></div>' +
    '</div>';

  const filterBarHtml =
    '<div class="filter-bar">' +
      '<div class="filter-left">' +
        '<div class="seg-ctrl">' +
          '<button type="button" class="' + (resState.mediaType === 'all' ? 'active' : '') + '" onclick="setResMediaType(\'all\')">全部</button>' +
          '<button type="button" class="' + (resState.mediaType === 'movie' ? 'active' : '') + '" onclick="setResMediaType(\'movie\')">电影</button>' +
          '<button type="button" class="' + (resState.mediaType === 'tv' ? 'active' : '') + '" onclick="setResMediaType(\'tv\')">剧集</button>' +
          '<button type="button" class="' + (resState.mediaType === 'unmatched' ? 'active' : '') + '" onclick="setResMediaType(\'unmatched\')">' + esc(unmatchedLabel) + '</button>' +
        '</div>' +
        '<form class="search-form" onsubmit="event.preventDefault(); submitResSearch();">' +
          '<input id="resSearchInput" type="text" value="' + esc(resState.q) + '" placeholder="搜片名 / TMDB ID / SHA1..." />' +
          (resState.q ? '<button type="button" class="search-clear" onclick="clearResSearch()">清空</button>' : '') +
          '<button type="submit" class="sm primary">搜索</button>' +
        '</form>' +
      '</div>' +
      '<div class="filter-right">' +
        '<div class="seg-ctrl">' +
          '<button type="button" class="' + (resState.view === 'wall' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'wall\')">海报墙</button>' +
          '<button type="button" class="' + (resState.view === 'list' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'list\')">文件表</button>' +
        '</div>' +
        '<label class="toggle-pill ' + (resState.onlineOnly ? 'on' : '') + '"><input type="checkbox" ' + (resState.onlineOnly ? 'checked' : '') + ' onchange="setResOnlineOnly(this.checked)" /> 仅看在线</label>' +
        (!useListMode ? (
          '<select class="select-ctrl" onchange="setResSort(this.value)" title="排序方式">' +
            '<option value="updated"' + (resState.sort === 'updated' ? ' selected' : '') + '>最新入池</option>' +
            '<option value="holders"' + (resState.sort === 'holders' ? ' selected' : '') + '>持有最多</option>' +
            '<option value="files"' + (resState.sort === 'files' ? ' selected' : '') + '>文件最多</option>' +
            '<option value="size"' + (resState.sort === 'size' ? ' selected' : '') + '>体积最大</option>' +
            '<option value="year"' + (resState.sort === 'year' ? ' selected' : '') + '>上映年份</option>' +
            '<option value="rating"' + (resState.sort === 'rating' ? ' selected' : '') + '>评分最高</option>' +
          '</select>'
        ) : '') +
      '</div>' +
    '</div>';

  let bannerHtml = '';
  if (!resState.loading && !resState.error) {
    if (resState.mediaType === 'unmatched' && resState.unmatchedCount > 0) {
      bannerHtml = '<div class="wall-banner' + (resState.resolverRunning ? '' : ' warn') + '">' +
        '<span>' + (resState.resolverRunning
          ? ('后台正在按片名与年份自动反查 TMDB ID（剩余 ' + Number(resState.unmatchedCount).toLocaleString('zh-CN') + ' 个文件），识别出的作品会自动归整到海报墙。')
          : ('网关支持按片名 + 年份本地同名继承及联网反查 TMDB ID，归整后将自动出现在海报墙中。')) + '</span>' +
        '<div class="row-actions">' +
          '<button type="button" id="bannerResolveBtn" class="sm primary" onclick="resolveUnmatchedNow(true)">启动后台识别 TMDB</button>' +
          '<button type="button" class="sm" onclick="openTmdbModal()">TMDB 设置</button>' +
        '</div>' +
      '</div>';
    } else if (!useListMode) {
      if (!resState.tmdbConfigured && !(resState.wallItems || []).some(x => x.poster_path)) {
        bannerHtml = '<div class="wall-banner warn">' +
          '<span>尚未配置 TMDB API Key，当前以默认藏书票封面展示。配置后将自动拉取并本地缓存高清海报、评分与中文简介。</span>' +
          '<button type="button" class="sm primary" onclick="openTmdbModal()">配置 TMDB</button>' +
        '</div>';
      } else if (resState.tmdbConfigured && resState.pendingMetadata > 0) {
        bannerHtml = '<div class="wall-banner">' +
          '<span>正在后台补全本页 ' + resState.pendingMetadata + ' 部作品的 TMDB 海报与评分，稍后自动刷新...</span>' +
          '<button type="button" class="sm" onclick="loadResourcesTab()">立即刷新</button>' +
        '</div>';
      } else if (resState.resolverRunning && resState.unmatchedCount > 0) {
        bannerHtml = '<div class="wall-banner">' +
          '<span>后台正在持续识别未归整片源（剩余 ' + Number(resState.unmatchedCount).toLocaleString('zh-CN') + ' 个文件），识别后将自动加入海报墙。</span>' +
          '<button type="button" class="sm" onclick="refreshAll()">刷新统计</button>' +
        '</div>';
      }
    }
  }

  if (resState.error) {
    return introHtml + filterBarHtml + '<div class="msg show err">' + esc(resState.error) + '</div>';
  }
  if (resState.loading) {
    return introHtml + filterBarHtml + '<div class="empty-box">正在加载片库数据...</div>';
  }

  if (useListMode) {
    const items = resState.listItems || [];
    const total = resState.listTotal || 0;
    const totalPages = Math.max(1, Math.ceil(total / 50));
    const rows = items.map(r => {
      const hasTmdb = Number(r.tmdb_id) > 0;
      const mType = (r.media_type === 'tv' || r.season > 0 || r.episode > 0) ? 'tv' : 'movie';
      const titleCell = hasTmdb
        ? ('<button type="button" class="link-btn" onclick="openMediaDetail(\'' + esc(mType) + '\',' + Number(r.tmdb_id) + ')"><strong>' + esc(r.tmdb_title || r.file_name) + '</strong></button>')
        : ('<strong>' + esc(r.tmdb_title || r.file_name) + '</strong>');
      return '<tr>' +
        '<td>' + titleCell + '<div class="sub mono">' + esc(r.file_name) + '</div></td>' +
        '<td>' + (hasTmdb ? ('TMDB ' + r.tmdb_id + (r.season ? (' S' + String(r.season).padStart(2,'0') + 'E' + String(r.episode).padStart(2,'0')) : '')) : '<span class="pill muted">未识别</span>') + '</td>' +
        '<td>' + (r.quality ? '<span class="pill accent">' + esc(r.quality) + '</span> ' : '') + fmtBytes(r.file_size) + '</td>' +
        '<td><span class="pill ' + (r.online_holders_count > 0 ? 'ok' : 'muted') + '">' + (r.online_holders_count || 0) + ' / ' + (r.total_holders_count || 0) + '</span></td>' +
        '<td class="mono"><button type="button" class="sm ghost mono" onclick="copySha1(\'' + esc(r.sha1) + '\')" title="' + esc(r.sha1) + '">' + esc(String(r.sha1 || '').slice(0, 12)) + '…</button></td>' +
      '</tr>';
    }).join('');
    const pager = total > 0 ? (
      '<div class="pager">' +
        '<span class="sub">共 ' + total.toLocaleString('zh-CN') + ' 个文件 · 第 ' + resState.page + ' / ' + totalPages + ' 页</span>' +
        '<div class="row-actions">' +
          '<button type="button" class="sm" ' + (resState.page <= 1 ? 'disabled' : '') + ' onclick="goResPage(' + (resState.page - 1) + ')">上一页</button>' +
          '<button type="button" class="sm" ' + (resState.page >= totalPages ? 'disabled' : '') + ' onclick="goResPage(' + (resState.page + 1) + ')">下一页</button>' +
        '</div>' +
      '</div>'
    ) : '';
    return introHtml + filterBarHtml + bannerHtml +
      '<div class="card"><div class="table-wrap"><table><thead><tr><th>资源名</th><th>TMDB / 集数</th><th>规格 / 大小</th><th>在线 / 总持有人</th><th>SHA1</th></tr></thead><tbody>' +
      (rows || '<tr><td colspan="5" class="sub">' + (resState.mediaType === 'unmatched' ? '没有未识别 TMDB 的文件' : '暂无符合条件的资源') + '</td></tr>') +
      '</tbody></table></div>' + pager + '</div>';
  }

  const items = resState.wallItems || [];
  const total = resState.wallTotal || 0;
  const totalPages = Math.max(1, Math.ceil(total / resState.pageSize));
  if (!items.length) {
    const emptyHint = resState.unmatchedCount > 0 && !resState.q && resState.mediaType === 'all'
      ? '当前没有带 TMDB ID 的影视资源，可点击上方「' + esc(unmatchedLabel) + '」查看未识别文件。'
      : '暂无符合筛选条件的影视作品';
    return introHtml + filterBarHtml + bannerHtml + '<div class="empty-box">' + emptyHint + '</div>';
  }

  const cardsHtml = items.map(item => {
    const isTv = item.media_type === 'tv';
    const posterUrl = buildPosterUrl(resState.posterBaseUrl, item.poster_path);
    const imgHtml = posterUrl
      ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(item.title) + '" loading="lazy" decoding="async" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id) + '</div>')
      : renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id);
    const countLabel = isTv
      ? ((item.season_count ? (item.season_count + '季 ') : '') + (item.episode_count > 0 ? (item.episode_count + '集') : (item.file_count + '文件')))
      : (item.file_count + ' 版本');
    const topQual = (item.qualities && item.qualities.length) ? item.qualities[0] : '';
    const leftSub = (item.year ? (item.year + ' · ') : '') + (isTv ? '剧集' : '电影');
    const rightSub = Number(item.vote_average) > 0
      ? ('<span class="p-rating">★ ' + Number(item.vote_average).toFixed(1) + '</span>')
      : ('<span>' + fmtBytes(item.total_size || 0) + '</span>');
    const onlineText = (item.online_holders || 0) + '/' + (item.total_holders || 0);
    const onlineTitle = item.online_holders > 0
      ? ('在线 ' + item.online_holders + ' / 共 ' + (item.total_holders || 0) + ' 节点 · 可用文件 ' + (item.online_files || 0) + '/' + (item.file_count || 0))
      : ('当前离线 · 共 ' + (item.total_holders || 0) + ' 节点持有');

    return '<article class="p-card" onclick="openMediaDetail(\'' + esc(item.media_type) + '\',' + Number(item.tmdb_id) + ')">' +
      '<div class="p-poster">' + imgHtml + '</div>' +
      '<div class="p-meta-block">' +
        '<div class="p-title" title="' + esc(item.title) + '">' + esc(item.title) + '</div>' +
        '<div class="p-sub"><span>' + esc(leftSub) + '</span>' + rightSub + '</div>' +
        '<div class="gallery-stamps">' +
          '<div class="stamp-group">' +
            (topQual ? '<span class="gallery-stamp accent">' + esc(topQual) + '</span>' : '') +
            '<span class="gallery-stamp">' + esc(countLabel) + '</span>' +
          '</div>' +
          '<span class="holder-stat ' + (item.online_holders > 0 ? 'on' : '') + '" title="' + esc(onlineTitle) + '">' +
            '<span class="dot tight ' + (item.online_holders > 0 ? 'on' : '') + '"></span>' + esc(onlineText) +
          '</span>' +
        '</div>' +
      '</div>' +
    '</article>';
  }).join('');

  const pagerHtml =
    '<div class="pager">' +
      '<span class="sub">共 ' + total.toLocaleString('zh-CN') + ' 部影视 · 第 ' + resState.page + ' / ' + totalPages + ' 页</span>' +
      '<div class="row-actions">' +
        '<button type="button" class="sm" ' + (resState.page <= 1 ? 'disabled' : '') + ' onclick="goResPage(' + (resState.page - 1) + ')">上一页</button>' +
        '<button type="button" class="sm" ' + (resState.page >= totalPages ? 'disabled' : '') + ' onclick="goResPage(' + (resState.page + 1) + ')">下一页</button>' +
      '</div>' +
    '</div>';

  return introHtml + filterBarHtml + bannerHtml + '<div class="poster-grid">' + cardsHtml + '</div>' + pagerHtml;
}

function render() {
  const panel = document.getElementById('panel');
  if (currentTab === 'resources') {
    panel.innerHTML = renderResourcesPanel();
  } else if (currentTab === 'nodes') {
    const ov = cache.overview || {};
    const intervalText = fmtInterval(ov.node_check_interval_sec);
    const lastCheckText = ov.last_node_check_at ? (fmtRelativeTime(ov.last_node_check_at) + '（' + fmtDateTime(ov.last_node_check_at) + '）') : '等待首次定时检测';
    const rows = cache.nodes.map(n => {
      const subParts = [n.node_id];
      if (n.apply_ip) subParts.push('IP: ' + n.apply_ip);
      const createdExact = n.created_at ? fmtDateTime(n.created_at) : '';
      return '<tr>' +
      '<td><button type="button" class="link-btn" onclick="openNodeDetail(\'' + esc(n.node_id) + '\',\'assisted\')"><span class="dot ' + (n.online ? 'on' : '') + '"></span><strong>' + esc(n.node_name) + '</strong></button>' +
        '<div class="sub mono">' + esc(subParts.join(' · ')) + '</div>' +
        (createdExact ? '<div class="sub mono">创建: ' + esc(createdExact) + '</div>' : '') +
      '</td>' +
      '<td><span class="pill ' + esc(n.status) + '">' + esc(n.status) + '</span></td>' +
      '<td>' + renderLastSeen(n) + '</td>' +
      '<td>' + renderUploadedStats(n) + '</td>' +
      '<td>' + esc(n.note || '-') + '</td>' +
      '<td><div>协助 ' + (n.assist_success_count || 0) + ' / ' + (n.assist_fail_count || 0) + '</div><div class="sub">请求 ' + (n.request_success_count || 0) + ' / ' + (n.request_fail_count || 0) + '</div></td>' +
      '<td class="row-actions">' +
        '<button class="sm" onclick="openNodeDetail(\'' + esc(n.node_id) + '\',\'assisted\')">详情</button>' +
        (n.status === 'pending' ? '<button class="sm good" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'approve\')">批准</button><button class="sm danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'reject\')">拒绝</button><button class="sm danger" onclick="deleteNode(\'' + esc(n.node_id) + '\')">删除</button>' : '') +
        (n.status === 'approved' ? '<button class="sm danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'revoke\')">吊销</button>' : '') +
        ((n.status === 'revoked' || n.status === 'rejected') ? '<button class="sm primary" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'enable\')">重新启用</button><button class="sm danger" onclick="deleteNode(\'' + esc(n.node_id) + '\')">删除</button>' : '') +
      '</td></tr>';
    }).join('');
    panel.innerHTML =
      '<div class="gallery-intro">' +
        '<div><h1>成员节点审批与管理</h1><p>自动在线检测：' + esc(intervalText) + ' · 上次检测：' + esc(lastCheckText) + ' · 点击节点名可查看协助与上传明细。</p></div>' +
        '<div class="intro-actions"><button id="checkNodesBtn" class="primary" onclick="checkNodesNow()">立即检测在线</button></div>' +
      '</div>' +
      '<div class="card"><div class="table-wrap"><table><thead><tr><th>节点名称 / ID</th><th>状态</th><th>最近在线</th><th>已上传资源</th><th>申请备注</th><th>协助 / 请求</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="7" class="sub">暂无节点</td></tr>') + '</tbody></table></div></div>';
  } else if (currentTab === 'invites') {
    const rows = cache.invites.map(inv => '<tr>' +
      '<td class="mono">' + esc(inv.code) + '</td>' +
      '<td>' + esc(inv.note || '-') + '</td>' +
      '<td>' + inv.used_count + ' / ' + inv.max_uses + '</td>' +
      '<td><span class="pill ' + (inv.revoked ? 'revoked' : 'approved') + '">' + (inv.revoked ? '已吊销' : '有效') + '</span></td>' +
      '<td>' + (!inv.revoked ? '<button class="sm danger" onclick="revokeInvite(\'' + esc(inv.code) + '\')">吊销</button>' : '-') + '</td></tr>').join('');
    panel.innerHTML =
      '<div class="gallery-intro">' +
        '<div><h1>一次性邀请码</h1><p>为新加入的成员节点发放受控邀请码，支持设置使用次数上限与随时吊销。</p></div>' +
      '</div>' +
      '<div class="card"><div class="panel-bar" style="justify-content:flex-start">' +
        '<input id="invNote" placeholder="备注（如：发给朋友A）" style="width:260px" />' +
        '<input id="invUses" type="number" value="1" min="1" max="50" style="width:90px" />' +
        '<button class="primary" onclick="createInvite()">生成邀请码</button></div>' +
        '<div class="table-wrap"><table><thead><tr><th>邀请码</th><th>备注</th><th>使用次数</th><th>状态</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无邀请码</td></tr>') + '</tbody></table></div></div>';
  } else {
    const rows = cache.audits.map(a => '<tr>' +
      '<td title="' + esc(fmtDateTime(a.created_at)) + '"><div>' + esc(fmtRelativeTime(a.created_at)) + '</div><div class="sub mono">' + esc(a.request_id) + '</div></td>' +
      '<td>' + renderPeerNode(a.requester_node_id, a.requester_node_name) + '<div class="sub">↓ 请求协助</div>' + renderPeerNode(a.holder_node_id, a.holder_node_name) + '</td>' +
      '<td>' + renderAuditResource(a) + '</td>' +
      '<td><span class="pill ' + esc(a.status) + '">' + esc(a.status) + (a.error_code ? (' · ' + esc(a.error_code)) : '') + '</span></td>' +
      '<td class="mono">' + (a.latency_ms || 0) + ' ms</td></tr>').join('');
    panel.innerHTML =
      '<div class="gallery-intro">' +
        '<div><h1>算签中转审计</h1><p>记录最近 50 次跨节点算签协作请求、命中资源、执行状态与往返耗时。</p></div>' +
      '</div>' +
      '<div class="card"><div class="table-wrap"><table><thead><tr><th>时间 / Request ID</th><th>请求 → 协助节点</th><th>资源</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无审计记录</td></tr>') + '</tbody></table></div></div>';
  }
}
refreshAll();
</script>
</body>
</html>`
