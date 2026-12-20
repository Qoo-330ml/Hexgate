package hexpoolserver

const adminLoginHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>HexPool 私密网关 · 登录</title>
<style>
  :root {
    --tmdb-navy: #032541;
    --tmdb-cyan: #01b4e4;
    --tmdb-mint: #1ed5a9;
    --tmdb-light-mint: #90cea1;
    --bg: #f4f7f9;
    --surface: #ffffff;
    --border: #dfe5ec;
    --text: #111827;
    --muted: #5b6778;
    --bad: #dc2626;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0; min-height: 100vh; display: flex; flex-direction: column;
    font-family: "Source Sans 3", "Source Sans Pro", -apple-system, BlinkMacSystemFont, "PingFang SC", "Helvetica Neue", Arial, sans-serif;
    background: var(--bg); color: var(--text);
  }
  .top-bar {
    height: 64px; background: var(--tmdb-navy); color: #fff;
    display: flex; align-items: center; padding: 0 28px;
    box-shadow: 0 2px 10px rgba(3,37,65,.18);
  }
  .brand {
    display: inline-flex; align-items: center; gap: 10px; text-decoration: none;
    font-weight: 800; font-size: 20px; letter-spacing: .08em;
    background: linear-gradient(to right, var(--tmdb-light-mint) 0%, var(--tmdb-cyan) 100%);
    -webkit-background-clip: text; -webkit-text-fill-color: transparent;
  }
  .brand-pill {
    width: 44px; height: 18px; border-radius: 999px;
    background: linear-gradient(to right, var(--tmdb-light-mint) 0%, var(--tmdb-cyan) 100%);
    display: inline-block;
  }
  .main {
    flex: 1; display: flex; align-items: center; justify-content: center; padding: 28px 16px;
  }
  .login-card {
    width: 100%; max-width: 400px; background: var(--surface); border: 1px solid var(--border);
    border-radius: 12px; padding: 30px 28px; box-shadow: 0 10px 30px rgba(3,37,65,.08);
  }
  h1 { margin: 0 0 6px; font-size: 22px; font-weight: 700; color: var(--tmdb-navy); }
  .desc { margin: 0 0 22px; color: var(--muted); font-size: 14px; line-height: 1.5; }
  label { display: block; font-size: 13px; font-weight: 600; color: #334155; margin-bottom: 6px; }
  input {
    width: 100%; font-size: 14px; border-radius: 8px; border: 1px solid #cbd5e1;
    background: #fff; color: var(--text); padding: 11px 13px; margin-bottom: 16px;
    outline: none; transition: border-color .15s, box-shadow .15s;
  }
  input:focus { border-color: var(--tmdb-cyan); box-shadow: 0 0 0 3px rgba(1,180,228,.16); }
  button {
    width: 100%; font-size: 15px; font-weight: 700; border-radius: 999px; border: none;
    background: linear-gradient(to right, var(--tmdb-mint) 0%, var(--tmdb-cyan) 100%);
    color: #fff; padding: 11px 16px; cursor: pointer; transition: opacity .15s, transform .12s;
  }
  button:hover:not(:disabled) { opacity: .94; }
  button:active:not(:disabled) { transform: scale(.99); }
  button:disabled { opacity: .6; cursor: not-allowed; }
  .err {
    margin-bottom: 16px; padding: 10px 12px; border-radius: 8px; font-size: 13px;
    background: #fef2f2; border: 1px solid #fecaca; color: #b91c1c;
    display: none;
  }
  .err.show { display: block; }
</style>
</head>
<body>
<div class="top-bar">
  <span class="brand">HEXPOOL</span>
  <span class="brand-pill" aria-hidden="true"></span>
</div>
<div class="main">
  <form class="login-card" id="loginForm" autocomplete="on">
    <h1>登录私密网关控制台</h1>
    <p class="desc">请输入管理员账号与密码以管理片库海报墙与成员节点。</p>
    <div id="err" class="err"></div>
    <label for="username">用户名</label>
    <input id="username" name="username" type="text" value="admin" required autocomplete="username" />
    <label for="password">密码</label>
    <input id="password" name="password" type="password" required autocomplete="current-password" autofocus />
    <button id="submitBtn" type="submit">登录</button>
  </form>
</div>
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
    btn.textContent = '登录';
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
<title>HexPool 私密网关控制台</title>
<style>
  :root {
    --tmdb-navy: #032541;
    --tmdb-navy-2: #063356;
    --tmdb-cyan: #01b4e4;
    --tmdb-mint: #1ed5a9;
    --tmdb-light-mint: #90cea1;
    --tmdb-score-bg: #081c22;
    --tmdb-green: #21d07a;
    --tmdb-yellow: #d2d531;
    --tmdb-pink: #db2360;
    --bg: #ffffff;
    --surface: #ffffff;
    --surface-soft: #f6f8fa;
    --border: #e3e8ef;
    --text: #0f172a;
    --text-2: #334155;
    --muted: #64748b;
    --good: #16a34a;
    --warn: #d97706;
    --bad: #dc2626;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    font-family: "Source Sans 3", "Source Sans Pro", -apple-system, BlinkMacSystemFont, "PingFang SC", "Helvetica Neue", Arial, sans-serif;
    background: var(--bg);
    color: var(--text);
    -webkit-font-smoothing: antialiased;
  }

  /* ---- TMDB Official Top Navigation Bar ---- */
  .tmdb-nav {
    position: sticky; top: 0; z-index: 60;
    background: var(--tmdb-navy); color: #fff;
    box-shadow: 0 2px 12px rgba(3,37,65,.22);
  }
  .tmdb-nav-inner {
    max-width: 1320px; margin: 0 auto; padding: 0 24px; min-height: 64px;
    display: flex; align-items: center; justify-content: space-between; gap: 16px; flex-wrap: wrap;
  }
  .nav-left { display: flex; align-items: center; gap: 22px; flex-wrap: wrap; }
  .brand-wrap {
    display: inline-flex; align-items: center; gap: 9px; cursor: pointer; user-select: none;
    padding: 10px 0;
  }
  .brand-text {
    font-size: 20px; font-weight: 900; letter-spacing: .09em; line-height: 1;
    background: linear-gradient(to right, var(--tmdb-light-mint) 0%, var(--tmdb-cyan) 100%);
    -webkit-background-clip: text; -webkit-text-fill-color: transparent;
  }
  .brand-pill {
    width: 40px; height: 16px; border-radius: 999px;
    background: linear-gradient(to right, var(--tmdb-light-mint) 0%, var(--tmdb-cyan) 100%);
  }
  .nav-links { display: flex; align-items: center; gap: 4px; flex-wrap: wrap; }
  .nav-link {
    background: transparent; border: none; color: rgba(255,255,255,.86);
    font-size: 14.5px; font-weight: 600; padding: 8px 13px; border-radius: 6px;
    cursor: pointer; display: inline-flex; align-items: center; gap: 6px;
    transition: background .15s, color .15s;
  }
  .nav-link:hover { background: rgba(255,255,255,.1); color: #fff; }
  .nav-link.active { color: #fff; background: rgba(1,180,228,.22); box-shadow: inset 0 -2px 0 var(--tmdb-cyan); }
  .nav-badge {
    font-size: 11px; font-weight: 700; padding: 1px 6px; border-radius: 999px;
    background: var(--tmdb-pink); color: #fff; line-height: 1.3;
  }
  .nav-right { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; padding: 8px 0; }
  .nav-user {
    font-size: 12.5px; font-weight: 600; color: rgba(255,255,255,.85);
    padding: 5px 10px; border-radius: 999px; background: rgba(255,255,255,.1);
  }
  .nav-btn {
    border: 1px solid rgba(255,255,255,.26); background: rgba(255,255,255,.06); color: #fff;
    font-size: 12.5px; font-weight: 600; padding: 6px 12px; border-radius: 6px; cursor: pointer;
    transition: background .15s, border-color .15s;
  }
  .nav-btn:hover { background: rgba(255,255,255,.16); border-color: rgba(255,255,255,.45); }
  .nav-btn.accent {
    border-color: rgba(30,213,169,.55);
    background: linear-gradient(to right, rgba(30,213,169,.22), rgba(1,180,228,.26));
    color: #e6fffb;
  }
  .nav-btn.accent:hover { background: linear-gradient(to right, rgba(30,213,169,.36), rgba(1,180,228,.4)); }
  .nav-btn.danger { border-color: rgba(248,113,113,.5); color: #fecaca; }
  .nav-btn.danger:hover { background: rgba(220,38,38,.35); color: #fff; }

  /* ---- TMDB Signature Welcome & Search Hero ---- */
  .tmdb-hero {
    position: relative; overflow: hidden;
    background: linear-gradient(120deg, rgba(3,37,65,.94) 0%, rgba(1,78,120,.84) 55%, rgba(3,37,65,.92) 100%);
    color: #fff;
  }
  .tmdb-hero-bg {
    position: absolute; inset: 0; background-size: cover; background-position: center 22%;
    opacity: .22; filter: saturate(.75); pointer-events: none; transition: opacity .35s ease;
  }
  .tmdb-hero-inner {
    position: relative; z-index: 2; max-width: 1320px; margin: 0 auto; padding: 34px 24px 30px;
  }
  .hero-title { margin: 0; font-size: 36px; font-weight: 800; letter-spacing: -.01em; line-height: 1.15; }
  .hero-sub { margin: 8px 0 22px; font-size: 17px; font-weight: 500; color: rgba(255,255,255,.88); }
  .hero-search-form {
    position: relative; display: flex; align-items: center; max-width: 960px;
    background: #fff; border-radius: 999px; box-shadow: 0 8px 24px rgba(0,0,0,.22);
    overflow: hidden;
  }
  .hero-search-form input {
    flex: 1; min-width: 0; border: none; background: transparent; color: #111827;
    font-size: 15px; padding: 13px 130px 13px 22px; outline: none;
  }
  .hero-search-form input::placeholder { color: #7c8a9d; }
  .hero-search-clear {
    position: absolute; right: 108px; border: none; background: transparent;
    color: #64748b; font-size: 13px; font-weight: 600; padding: 6px 10px; cursor: pointer;
  }
  .hero-search-clear:hover { color: #0f172a; }
  .hero-search-btn {
    position: absolute; right: 0; top: 0; bottom: 0; border: none; border-radius: 999px;
    padding: 0 28px; font-size: 15px; font-weight: 700; color: #fff; cursor: pointer;
    background: linear-gradient(to right, var(--tmdb-mint) 0%, var(--tmdb-cyan) 100%);
    transition: filter .15s;
  }
  .hero-search-btn:hover { filter: brightness(1.06); }
  .hero-metrics {
    margin-top: 20px; display: flex; flex-wrap: wrap; gap: 10px;
  }
  .hero-metric {
    display: inline-flex; align-items: center; gap: 8px; padding: 7px 14px;
    border-radius: 999px; background: rgba(255,255,255,.11); border: 1px solid rgba(255,255,255,.16);
    backdrop-filter: blur(6px); font-size: 13px; color: rgba(255,255,255,.92);
  }
  .hero-metric strong { font-size: 15px; color: #fff; font-variant-numeric: tabular-nums; }
  .hero-metric.clickable { cursor: pointer; }
  .hero-metric.clickable:hover { background: rgba(255,255,255,.2); }

  /* ---- Main White Content Container ---- */
  .main-wrap { max-width: 1320px; margin: 0 auto; padding: 24px 24px 68px; }
  .msg {
    margin-bottom: 16px; padding: 11px 14px; border-radius: 8px; font-size: 13.5px;
    display: none; font-weight: 500;
  }
  .msg.show { display: block; }
  .msg.ok { background: #ecfdf5; border: 1px solid #a7f3d0; color: #065f46; }
  .msg.err { background: #fef2f2; border: 1px solid #fecaca; color: #991b1b; }

  /* ---- Form Controls & Buttons (Light TMDB Surface) ---- */
  input, select, button {
    font-family: inherit; font-size: 13.5px; border-radius: 8px;
    border: 1px solid #cbd5e1; background: #fff; color: var(--text); padding: 7px 11px;
  }
  input:focus, select:focus { outline: none; border-color: var(--tmdb-cyan); box-shadow: 0 0 0 3px rgba(1,180,228,.14); }
  button { cursor: pointer; font-weight: 600; transition: background .15s, border-color .15s, color .15s; }
  button:hover:not(:disabled) { border-color: #94a3b8; background: #f8fafc; }
  button.primary {
    background: var(--tmdb-navy); border-color: var(--tmdb-navy); color: #fff;
  }
  button.primary:hover:not(:disabled) { background: var(--tmdb-navy-2); border-color: var(--tmdb-navy-2); }
  button.tmdb-grad {
    border: none; color: #fff;
    background: linear-gradient(to right, var(--tmdb-mint) 0%, var(--tmdb-cyan) 100%);
  }
  button.tmdb-grad:hover:not(:disabled) { filter: brightness(1.05); }
  button.good { background: #16a34a; border-color: #16a34a; color: #fff; }
  button.good:hover:not(:disabled) { background: #15803d; }
  button.danger { background: #fff; border-color: #fca5a5; color: #dc2626; }
  button.danger:hover:not(:disabled) { background: #fef2f2; border-color: #ef4444; }
  button.ghost { background: transparent; border-color: #dbe3ec; color: var(--text-2); }
  button.ghost:hover:not(:disabled) { background: #f1f5f9; color: var(--text); }
  button.sm { font-size: 12px; padding: 5px 10px; }
  button:disabled { opacity: .5; cursor: not-allowed; }

  /* ---- TMDB Signature Pill Switcher & Section Bar ---- */
  .section-bar {
    display: flex; align-items: center; justify-content: space-between; gap: 14px;
    flex-wrap: wrap; margin-bottom: 18px;
  }
  .section-left { display: flex; align-items: center; gap: 16px; flex-wrap: wrap; }
  .section-title { margin: 0; font-size: 22px; font-weight: 700; color: #000; }
  .section-right { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }

  .tmdb-pill-group {
    display: inline-flex; align-items: center; border: 1px solid var(--tmdb-navy);
    border-radius: 999px; background: #fff; overflow: hidden; padding: 0;
  }
  .tmdb-pill-group button {
    border: none; border-radius: 999px; background: transparent; color: var(--tmdb-navy);
    font-size: 13.5px; font-weight: 700; padding: 6px 16px; margin: 0; white-space: nowrap;
  }
  .tmdb-pill-group button:hover { background: rgba(3,37,65,.06); }
  .tmdb-pill-group button.active {
    background: var(--tmdb-navy);
  }
  .tmdb-pill-group button.active span {
    background: linear-gradient(to right, #c0fecf 0%, #1ed5a9 100%);
    -webkit-background-clip: text; -webkit-text-fill-color: transparent;
  }
  .check-pill {
    display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px;
    border-radius: 999px; border: 1px solid #cbd5e1; background: #fff;
    font-size: 13px; font-weight: 600; color: var(--text-2); cursor: pointer; user-select: none;
  }
  .check-pill.on { border-color: var(--tmdb-cyan); background: rgba(1,180,228,.08); color: var(--tmdb-navy); }
  .check-pill input[type=checkbox] { width: auto; margin: 0; accent-color: var(--tmdb-navy); }
  .sort-select {
    border-radius: 999px; padding: 6px 14px; font-size: 13px; font-weight: 600;
    border: 1px solid #cbd5e1; color: var(--tmdb-navy); background: #fff;
  }

  .wall-banner {
    display: flex; align-items: center; justify-content: space-between; gap: 12px; flex-wrap: wrap;
    margin-bottom: 18px; padding: 11px 16px; border-radius: 10px; font-size: 13px;
    background: #eff9fd; border: 1px solid #bae6fd; color: #075985;
  }
  .wall-banner.warn { background: #fffbeb; border-color: #fde68a; color: #92400e; }

  /* ---- TMDB Official Poster Wall Cards ---- */
  .poster-grid {
    display: grid; grid-template-columns: repeat(auto-fill, minmax(172px, 1fr)); gap: 22px 18px;
  }
  .poster-card {
    display: flex; flex-direction: column; cursor: pointer; min-width: 0;
    background: #fff; border: 1px solid var(--border); border-radius: 10px;
    box-shadow: 0 2px 8px rgba(0,0,0,.08); overflow: hidden;
    transition: transform .18s ease, box-shadow .18s ease, border-color .18s ease;
  }
  .poster-card:hover {
    transform: translateY(-4px);
    box-shadow: 0 12px 24px rgba(3,37,65,.15);
    border-color: rgba(1,180,228,.55);
  }
  .poster-media {
    position: relative; width: 100%; aspect-ratio: 2 / 3; overflow: hidden;
    background: linear-gradient(155deg, #0b3558 0%, #032541 100%);
  }
  .poster-media img {
    width: 100%; height: 100%; object-fit: cover; display: block;
    transition: transform .28s ease;
  }
  .poster-card:hover .poster-media img { transform: scale(1.03); }
  .poster-fallback {
    position: absolute; inset: 0; display: flex; flex-direction: column; align-items: center; justify-content: center;
    padding: 18px; text-align: center; gap: 8px; color: #fff;
    background:
      radial-gradient(circle at 20% 20%, rgba(1,180,228,.28), transparent 55%),
      radial-gradient(circle at 85% 85%, rgba(30,213,169,.22), transparent 50%),
      linear-gradient(160deg, #053358 0%, #032541 100%);
  }
  .poster-fallback.tv {
    background:
      radial-gradient(circle at 20% 20%, rgba(30,213,169,.28), transparent 55%),
      radial-gradient(circle at 85% 85%, rgba(1,180,228,.24), transparent 50%),
      linear-gradient(160deg, #073854 0%, #032541 100%);
  }
  .poster-fallback-badge {
    font-size: 11px; font-weight: 800; letter-spacing: .08em; padding: 3px 9px; border-radius: 999px;
    background: rgba(255,255,255,.14); color: #c0fecf;
  }
  .poster-fallback-title {
    font-size: 14px; font-weight: 700; line-height: 1.35; color: #fff;
    display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden;
    word-break: break-word;
  }
  .poster-top-tags {
    position: absolute; top: 8px; left: 8px; right: 8px; z-index: 2;
    display: flex; align-items: center; justify-content: space-between; gap: 6px;
    pointer-events: none;
  }
  .poster-badge {
    display: inline-flex; align-items: center; gap: 4px; padding: 2px 8px; border-radius: 999px;
    font-size: 11px; font-weight: 700; color: #fff;
    background: rgba(3,37,65,.78); backdrop-filter: blur(6px);
    border: 1px solid rgba(255,255,255,.16);
  }
  .poster-qual-bar {
    position: absolute; right: 8px; bottom: 8px; z-index: 2;
    display: flex; gap: 4px; flex-wrap: wrap; justify-content: flex-end;
    pointer-events: none;
  }
  .qual-chip {
    font-size: 10px; font-weight: 800; letter-spacing: .03em; padding: 2px 6px; border-radius: 4px;
    background: rgba(3,37,65,.84); color: #90cea1; border: 1px solid rgba(144,206,161,.35);
    backdrop-filter: blur(4px);
  }

  /* ---- TMDB Signature Circular User Score Donut ---- */
  .score-ring-wrap {
    position: relative; z-index: 3; margin: -20px 0 0 11px; width: 40px; height: 40px;
  }
  .score-ring {
    width: 40px; height: 40px; border-radius: 50%; padding: 3px;
    background: var(--tmdb-score-bg);
    box-shadow: 0 3px 10px rgba(0,0,0,.28);
    display: flex; align-items: center; justify-content: center;
  }
  .score-ring-track {
    width: 100%; height: 100%; border-radius: 50%;
    display: flex; align-items: center; justify-content: center;
  }
  .score-ring-inner {
    width: 28px; height: 28px; border-radius: 50%; background: var(--tmdb-score-bg);
    color: #fff; font-size: 11.5px; font-weight: 800; font-variant-numeric: tabular-nums;
    display: flex; align-items: center; justify-content: center; line-height: 1;
  }
  .score-ring-inner sup { font-size: 7px; font-weight: 700; margin-left: 1px; opacity: .9; }
  .score-ring.lg { width: 60px; height: 60px; padding: 4px; }
  .score-ring.lg .score-ring-inner { width: 44px; height: 44px; font-size: 17px; }
  .score-ring.lg .score-ring-inner sup { font-size: 9px; }

  .card-body { padding: 7px 12px 12px; display: flex; flex-direction: column; flex: 1; }
  .card-title {
    font-size: 15px; font-weight: 700; color: #000; line-height: 1.3;
    display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden;
    transition: color .15s;
  }
  .poster-card:hover .card-title { color: var(--tmdb-cyan); }
  .card-sub {
    margin-top: 4px; font-size: 12.5px; color: var(--muted); font-variant-numeric: tabular-nums;
  }
  .card-foot {
    margin-top: auto; padding-top: 9px; border-top: 1px solid #f1f5f9;
    display: flex; align-items: center; justify-content: space-between; gap: 6px;
    font-size: 11.5px; color: var(--muted); font-variant-numeric: tabular-nums;
  }
  .online-pill-mini {
    display: inline-flex; align-items: center; gap: 5px; font-weight: 600;
    color: #15803d;
  }
  .online-pill-mini.off { color: #64748b; }

  /* ---- Tables & Admin Cards (Clean Light TMDB Style) ---- */
  .card {
    background: var(--surface); border: 1px solid var(--border);
    border-radius: 10px; padding: 18px; box-shadow: 0 2px 8px rgba(0,0,0,.05);
    overflow-x: auto;
  }
  .panel-bar {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    flex-wrap: wrap; margin-bottom: 14px; padding-bottom: 12px; border-bottom: 1px solid var(--border);
  }
  table { width: 100%; border-collapse: collapse; font-size: 13.5px; }
  th, td { text-align: left; padding: 11px 10px; border-bottom: 1px solid var(--border); vertical-align: middle; }
  th { color: var(--muted); font-weight: 700; font-size: 12px; text-transform: uppercase; letter-spacing: .03em; background: var(--surface-soft); }
  tbody tr:hover { background: #f8fbff; }
  .table-wrap { overflow-x: auto; }
  .pill {
    display: inline-flex; align-items: center; gap: 4px; padding: 2px 9px;
    border-radius: 999px; font-size: 11.5px; font-weight: 700; white-space: nowrap;
  }
  .pill.approved, .pill.ok { background: #dcfce7; color: #15803d; }
  .pill.pending, .pill.warn { background: #fef3c7; color: #b45309; }
  .pill.rejected, .pill.revoked, .pill.failed { background: #fee2e2; color: #b91c1c; }
  .pill.info { background: #e0f2fe; color: #0369a1; }
  .pill.muted { background: #f1f5f9; color: #475569; }
  .dot { display: inline-block; width: 8px; height: 8px; border-radius: 50%; margin-right: 6px; background: #94a3b8; flex-shrink: 0; }
  .dot.on { background: var(--tmdb-green); box-shadow: 0 0 0 3px rgba(33,208,122,.22); }
  .row-actions { display: flex; gap: 6px; flex-wrap: wrap; align-items: center; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; }
  .sub { color: var(--muted); font-size: 12.5px; }
  .online-text { color: #15803d; font-weight: 700; }
  .link-btn {
    background: none; border: none; padding: 0; color: var(--tmdb-navy); font: inherit;
    font-weight: 700; text-align: left; cursor: pointer; display: inline-flex; align-items: center;
  }
  .link-btn:hover { color: var(--tmdb-cyan); text-decoration: underline; background: none; }
  .pager {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    margin-top: 20px; padding-top: 14px; border-top: 1px solid var(--border); flex-wrap: wrap;
  }
  .empty-box {
    padding: 48px 16px; text-align: center; color: var(--muted); font-size: 14px;
    border: 1px dashed #cbd5e1; border-radius: 10px; background: var(--surface-soft);
  }

  /* ---- Modals ---- */
  .modal-bg {
    position: fixed; inset: 0; background: rgba(3,20,36,.72); backdrop-filter: blur(3px);
    display: none; align-items: center; justify-content: center; padding: 18px; z-index: 100;
  }
  .modal-bg.show { display: flex; }
  #nodeDetailModal { z-index: 120; }
  #tmdbModal { z-index: 130; }
  .modal {
    width: 100%; max-width: 440px; background: #fff; border: 1px solid var(--border);
    border-radius: 12px; padding: 22px 24px; box-shadow: 0 24px 60px rgba(3,20,36,.35);
    color: var(--text);
  }
  .modal.modal-lg {
    max-width: 1040px; max-height: 90vh; display: flex; flex-direction: column;
    padding: 0; overflow: hidden; border: none;
  }
  .modal-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 12px;
    padding: 15px 22px; background: var(--tmdb-navy); color: #fff; flex-wrap: wrap;
  }
  .modal-hd-title { display: flex; align-items: center; gap: 9px; flex-wrap: wrap; min-width: 0; }
  .modal-hd h2 { margin: 0; font-size: 17px; font-weight: 700; color: #fff; }
  .modal-hd .sub { color: rgba(255,255,255,.72); }
  .modal-body { padding: 0; overflow-y: auto; flex: 1; background: #fff; }
  .modal-body.padded { padding: 20px 24px 24px; }
  .modal h2 { margin: 0 0 12px; font-size: 18px; color: var(--tmdb-navy); }
  .modal label.fld { display: block; font-size: 12.5px; font-weight: 700; color: #334155; margin: 11px 0 5px; }
  .modal input:not([type=checkbox]) { width: 100%; margin-bottom: 4px; }
  .modal-actions { display: flex; gap: 8px; justify-content: flex-end; margin-top: 16px; flex-wrap: wrap; align-items: center; }
  .check-line { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--muted); cursor: pointer; user-select: none; }
  .check-line input[type=checkbox] { width: auto; margin: 0; accent-color: var(--tmdb-navy); }
  .tmdb-stat-box {
    background: var(--surface-soft); border: 1px solid var(--border); border-radius: 8px;
    padding: 10px 12px; margin-top: 12px; font-size: 12.5px; color: var(--muted);
    display: flex; flex-wrap: wrap; gap: 12px;
  }
  .tmdb-stat-box strong { color: var(--tmdb-navy); }

  /* ---- TMDB Official Media Detail Hero + White Content Body ---- */
  .md-hero-banner {
    position: relative; color: #fff; overflow: hidden;
    background: var(--tmdb-navy);
  }
  .md-hero-backdrop {
    position: absolute; inset: 0; background-size: cover; background-position: center 20%;
    opacity: .26; filter: saturate(.85); pointer-events: none;
  }
  .md-hero-scrim {
    position: relative; z-index: 2; padding: 26px 28px 24px;
    background: linear-gradient(to right, rgba(3,37,65,.95) 14%, rgba(3,37,65,.82) 55%, rgba(3,37,65,.88) 100%);
  }
  .md-hero-top-actions {
    position: absolute; top: 14px; right: 16px; z-index: 4; display: flex; gap: 8px;
  }
  .md-hero-grid { display: flex; gap: 24px; align-items: flex-start; }
  .md-poster {
    width: 176px; flex-shrink: 0; aspect-ratio: 2 / 3; border-radius: 10px; overflow: hidden;
    position: relative; background: #063356; box-shadow: 0 12px 30px rgba(0,0,0,.45);
    border: 1px solid rgba(255,255,255,.14);
  }
  .md-poster img { width: 100%; height: 100%; object-fit: cover; display: block; }
  .md-info { flex: 1; min-width: 0; padding-right: 110px; }
  .md-title { margin: 0; font-size: 28px; font-weight: 800; line-height: 1.2; color: #fff; }
  .md-year { font-weight: 400; color: rgba(255,255,255,.72); margin-left: 6px; }
  .md-facts {
    margin-top: 8px; display: flex; flex-wrap: wrap; align-items: center; gap: 8px;
    font-size: 13px; color: rgba(255,255,255,.86);
  }
  .md-fact-tag {
    padding: 2px 8px; border-radius: 4px; border: 1px solid rgba(255,255,255,.35);
    font-size: 11.5px; font-weight: 700; color: #fff;
  }
  .md-fact-link {
    color: #7dd3fc; text-decoration: none; font-weight: 600;
  }
  .md-fact-link:hover { text-decoration: underline; color: #bae6fd; }
  .md-score-row {
    margin-top: 16px; display: flex; align-items: center; gap: 18px; flex-wrap: wrap;
  }
  .md-score-box { display: inline-flex; align-items: center; gap: 10px; }
  .md-score-lbl { font-size: 13px; font-weight: 700; line-height: 1.25; color: #fff; }
  .md-hero-pills { display: flex; flex-wrap: wrap; gap: 8px; }
  .md-hero-pill {
    padding: 6px 12px; border-radius: 999px; background: rgba(255,255,255,.12);
    border: 1px solid rgba(255,255,255,.16); font-size: 12.5px; color: rgba(255,255,255,.92);
  }
  .md-hero-pill strong { color: #fff; }
  .md-overview-title {
    margin: 16px 0 5px; font-size: 14px; font-weight: 700; color: rgba(255,255,255,.94);
  }
  .md-overview {
    margin: 0; font-size: 13.5px; line-height: 1.62; color: rgba(255,255,255,.84);
    max-height: 88px; overflow-y: auto;
  }
  .md-content { padding: 22px 28px 28px; background: #fff; }
  .md-section-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    margin: 0 0 14px; flex-wrap: wrap;
  }
  .md-section-hd h3 { margin: 0; font-size: 17px; font-weight: 800; color: var(--tmdb-navy); }

  /* ---- Version & Episode Cards (TMDB White Surface) ---- */
  .ver-list { display: flex; flex-direction: column; gap: 10px; }
  .ver-item {
    background: #fff; border: 1px solid var(--border); border-left: 4px solid #cbd5e1;
    border-radius: 8px; padding: 12px 14px; box-shadow: 0 1px 4px rgba(0,0,0,.04);
  }
  .ver-item.is-online { border-left-color: var(--tmdb-green); }
  .ver-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 12px; flex-wrap: wrap; }
  .ver-name { font-size: 13.5px; font-weight: 700; word-break: break-all; color: var(--text); }
  .ver-badges { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 6px; align-items: center; }
  .holders-row {
    display: flex; flex-wrap: wrap; gap: 7px; align-items: center;
    margin-top: 10px; padding-top: 9px; border-top: 1px dashed #e2e8f0;
  }
  .holder-chip {
    display: inline-flex; align-items: center; gap: 6px; padding: 4px 11px; border-radius: 999px;
    font-size: 12px; font-weight: 600; background: var(--surface-soft);
    border: 1px solid #dbe3ec; color: var(--tmdb-navy); cursor: pointer;
  }
  .holder-chip:hover { border-color: var(--tmdb-cyan); background: #eff9fd; color: #0284c7; }
  .holder-chip .dot { margin-right: 0; width: 7px; height: 7px; }

  .season-tabs { display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 16px; }
  .season-tab {
    border: 1px solid var(--tmdb-navy); border-radius: 999px; padding: 6px 15px;
    font-size: 13px; font-weight: 700; color: var(--tmdb-navy); background: #fff;
    cursor: pointer; user-select: none; transition: all .15s;
  }
  .season-tab:hover { background: rgba(3,37,65,.06); }
  .season-tab.active { background: var(--tmdb-navy); color: #fff; }
  .season-tab.active .sub { color: rgba(255,255,255,.78); }

  .ep-card {
    background: #fff; border: 1px solid var(--border); border-radius: 10px;
    margin-bottom: 12px; overflow: hidden; box-shadow: 0 2px 6px rgba(0,0,0,.04);
  }
  .ep-hd {
    display: flex; align-items: center; justify-content: space-between; gap: 10px;
    padding: 10px 14px; background: var(--surface-soft); border-bottom: 1px solid var(--border);
    flex-wrap: wrap;
  }
  .ep-code {
    display: inline-block; padding: 2px 9px; border-radius: 6px;
    background: var(--tmdb-navy); color: #fff; font-weight: 800; font-size: 12.5px;
  }
  .ep-body { padding: 12px 14px; display: flex; flex-direction: column; gap: 8px; }

  /* ---- Detail Stats & Inner Tabs (Node Modal) ---- */
  .detail-stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px; margin-bottom: 18px; }
  .detail-stat { background: var(--surface-soft); border: 1px solid var(--border); border-radius: 10px; padding: 12px 14px; }
  .detail-stat .k { color: var(--muted); font-size: 12px; font-weight: 600; }
  .detail-stat .v { font-size: 18px; font-weight: 800; margin-top: 4px; color: var(--tmdb-navy); }
  .inner-tabs { display: flex; gap: 8px; margin-bottom: 14px; flex-wrap: wrap; }
  .inner-tab {
    padding: 7px 14px; border-radius: 999px; border: 1px solid #cbd5e1;
    background: #fff; color: var(--text-2); font-size: 13px; font-weight: 700; cursor: pointer;
  }
  .inner-tab.active { background: var(--tmdb-navy); border-color: var(--tmdb-navy); color: #fff; }

  @media (max-width: 720px) {
    .tmdb-nav-inner { padding: 8px 14px; }
    .tmdb-hero-inner { padding: 24px 16px 22px; }
    .hero-title { font-size: 26px; }
    .hero-sub { font-size: 14.5px; }
    .main-wrap { padding: 18px 14px 56px; }
    .poster-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px 12px; }
    .md-hero-grid { flex-direction: column; }
    .md-poster { width: 128px; }
    .md-info { padding-right: 0; }
    .md-content { padding: 16px; }
  }
</style>
</head>
<body>

<nav class="tmdb-nav">
  <div class="tmdb-nav-inner">
    <div class="nav-left">
      <div class="brand-wrap" onclick="switchTab('resources')" title="返回片库海报墙">
        <span class="brand-text">HEXPOOL</span>
        <span class="brand-pill" aria-hidden="true"></span>
      </div>
      <div class="nav-links">
        <button type="button" class="nav-link active" data-tab="resources" onclick="switchTab('resources')">片库海报墙</button>
        <button type="button" class="nav-link" data-tab="nodes" onclick="switchTab('nodes')">成员节点 <span id="navPendingBadge" class="nav-badge" style="display:none">0</span></button>
        <button type="button" class="nav-link" data-tab="invites" onclick="switchTab('invites')">邀请码</button>
        <button type="button" class="nav-link" data-tab="audits" onclick="switchTab('audits')">算签审计</button>
      </div>
    </div>
    <div class="nav-right">
      <span class="nav-user" id="userTag">admin</span>
      <button type="button" class="nav-btn accent" onclick="openTmdbModal()">TMDB 设置</button>
      <button type="button" class="nav-btn" onclick="refreshAll()">刷新</button>
      <button type="button" class="nav-btn" onclick="openPwdModal()">修改密码</button>
      <button type="button" class="nav-btn danger" onclick="logout()">退出</button>
    </div>
  </div>
</nav>

<section class="tmdb-hero" id="tmdbHero">
  <div class="tmdb-hero-bg" id="heroBg"></div>
  <div class="tmdb-hero-inner">
    <h1 class="hero-title">欢迎来到 HexPool。</h1>
    <p class="hero-sub">私密共享片库控制台 · 零 Cookie 中转 · 自动按影视作品归整多版本与在线节点。</p>
    <form class="hero-search-form" onsubmit="event.preventDefault(); submitHeroSearch();">
      <input id="heroSearchInput" type="text" placeholder="搜索电影、剧集、TMDB ID、文件名或 SHA1..." />
      <button type="button" id="heroClearBtn" class="hero-search-clear" style="display:none" onclick="clearResSearch()">清空</button>
      <button type="submit" class="hero-search-btn">搜索</button>
    </form>
    <div class="hero-metrics">
      <div class="hero-metric clickable" onclick="switchTab('resources')"><span>共享影视</span><strong id="mTitles">-</strong><span>部</span></div>
      <div class="hero-metric clickable" onclick="switchTab('resources')"><span>唯一文件</span><strong id="mRes">-</strong><span>个</span></div>
      <div class="hero-metric clickable" onclick="switchTab('nodes')"><span>在线 / 节点</span><strong id="mNodes">-</strong></div>
      <div class="hero-metric"><span>持有副本</span><strong id="mHolders">-</strong><span>条</span></div>
      <div class="hero-metric clickable" id="mUnmatchedChip" style="display:none" onclick="openUnmatchedFromHero()"><span>未识别</span><strong id="mUnmatched">0</strong></div>
      <div class="hero-metric clickable" id="mPendingChip" style="display:none" onclick="switchTab('nodes')"><span>待审批节点</span><strong id="mPending">0</strong></div>
    </div>
  </div>
</section>

<main class="main-wrap">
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
  <form class="modal" id="tmdbForm" style="max-width:500px">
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
    <div class="modal-actions">
      <button type="button" id="tmdbTestBtn" onclick="testTmdbSettings()">测试连接</button>
      <button type="button" id="tmdbSyncBtn" onclick="syncTmdbNow()">立即补全海报</button>
      <span style="flex:1"></span>
      <button type="button" onclick="closeTmdbModal()">关闭</button>
      <button class="tmdb-grad" type="submit" id="tmdbSaveBtn">保存设置</button>
    </div>
  </form>
</div>

<!-- Media Wall Detail Modal (TMDB Official Detail Style) -->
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
        <span id="ndDot" class="dot"></span>
        <h2 id="ndTitle">节点详情</h2>
        <span id="ndStatus" class="pill"></span>
        <span id="ndId" class="sub mono"></span>
      </div>
      <div class="row-actions">
        <button type="button" class="nav-btn" id="ndRefreshBtn" onclick="reloadNodeDetail()">刷新</button>
        <button type="button" class="nav-btn" onclick="closeNodeDetail()">关闭</button>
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
function syncHeroSearchUI() {
  const inp = document.getElementById('heroSearchInput');
  const clr = document.getElementById('heroClearBtn');
  if (inp && document.activeElement !== inp) inp.value = resState.q || '';
  if (clr) clr.style.display = resState.q ? '' : 'none';
}
function updateHeroBackdrop() {
  const bg = document.getElementById('heroBg');
  if (!bg) return;
  const firstWithBg = (resState.wallItems || []).find(x => x.backdrop_path) || (resState.wallItems || []).find(x => x.poster_path);
  if (firstWithBg) {
    const p = firstWithBg.backdrop_path || firstWithBg.poster_path;
    const base = firstWithBg.backdrop_path ? buildBackdropUrl(resState.posterBaseUrl, p) : buildPosterUrl(resState.posterBaseUrl, p);
    bg.style.backgroundImage = 'url("' + base.replace(/"/g, '') + '")';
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
    document.getElementById('mTitles').textContent = ov.total_titles ?? 0;
    document.getElementById('mRes').textContent = ov.total_resources ?? 0;
    document.getElementById('mNodes').textContent = (ov.online_nodes ?? 0) + ' / ' + (ov.approved_nodes ?? 0);
    document.getElementById('mHolders').textContent = ov.total_holders ?? 0;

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
  syncHeroSearchUI();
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
    resState.loading = false;
    updateHeroBackdrop();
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

function submitHeroSearch() {
  const el = document.getElementById('heroSearchInput');
  resState.q = el ? el.value.trim() : '';
  resState.page = 1;
  resState.autoPollCount = 0;
  if (currentTab !== 'resources') {
    currentTab = 'resources';
    document.querySelectorAll('.nav-link').forEach(x => x.classList.toggle('active', x.dataset.tab === 'resources'));
  }
  loadResourcesTab();
}
function openUnmatchedFromHero() {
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
  syncHeroSearchUI();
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
  box.innerHTML =
    '<span>池内影视：<strong>' + (s.total_titles || 0) + '</strong> 部</span>' +
    '<span>已缓存海报：<strong>' + (s.cached_ok || 0) + '</strong></span>' +
    '<span>待补全：<strong>' + (s.pending_count || 0) + '</strong></span>' +
    (s.cached_not_found ? '<span>未找到：<strong>' + s.cached_not_found + '</strong></span>' : '') +
    (s.queue_len ? '<span>队列中：<strong>' + s.queue_len + '</strong></span>' : '');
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
    btn.textContent = '立即补全海报';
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
function renderScoreRing(voteAvg, sizeClass) {
  const hasScore = Number(voteAvg) > 0;
  const pct = hasScore ? Math.max(0, Math.min(100, Math.round(Number(voteAvg) * 10))) : 0;
  let fg = '#666666';
  let track = '#334155';
  if (hasScore) {
    if (pct >= 70) { fg = '#21d07a'; track = '#204529'; }
    else if (pct >= 40) { fg = '#d2d531'; track = '#423d0f'; }
    else { fg = '#db2360'; track = '#571435'; }
  }
  const bg = hasScore
    ? ('conic-gradient(' + fg + ' ' + (pct * 3.6) + 'deg, ' + track + ' 0deg)')
    : ('conic-gradient(' + track + ' 360deg, ' + track + ' 0deg)');
  const label = hasScore ? (pct + '<sup>%</sup>') : 'NR';
  const cls = 'score-ring' + (sizeClass ? (' ' + sizeClass) : '');
  const titleAttr = hasScore ? ('TMDB 评分 ' + Number(voteAvg).toFixed(1) + ' / 10') : '暂无 TMDB 评分';
  return '<div class="' + cls + '" title="' + esc(titleAttr) + '">' +
    '<div class="score-ring-track" style="background:' + bg + '">' +
      '<div class="score-ring-inner">' + label + '</div>' +
    '</div>' +
  '</div>';
}
function buildPosterUrl(base, path) {
  if (!path) return '';
  const cleanBase = String(base || 'https://image.tmdb.org/t/p/w342').replace(/\/+$/, '');
  const cleanPath = String(path).startsWith('/') ? String(path) : ('/' + String(path));
  return cleanBase + cleanPath;
}
function buildBackdropUrl(base, path) {
  if (!path) return '';
  let cleanBase = String(base || 'https://image.tmdb.org/t/p/w342').replace(/\/+$/, '');
  cleanBase = cleanBase.replace(/\/t\/p\/[^/]+$/i, '/t/p/w1280');
  const cleanPath = String(path).startsWith('/') ? String(path) : ('/' + String(path));
  return cleanBase + cleanPath;
}
function renderPosterFallbackHTML(mediaType, title, tmdbId) {
  const isTv = mediaType === 'tv';
  return '<div class="poster-fallback ' + (isTv ? 'tv' : '') + '">' +
    '<span class="poster-fallback-badge">' + (isTv ? 'TV SERIES' : 'MOVIE') + '</span>' +
    '<div class="poster-fallback-title">' + esc(title || ('TMDB #' + tmdbId)) + '</div>' +
    (tmdbId ? '<div style="font-size:11px;opacity:.72" class="mono">TMDB #' + esc(tmdbId) + '</div>' : '') +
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

/* ---- Media Detail Modal (TMDB Official Style) ---- */
function renderVersionCard(f) {
  const badges = [];
  if (f.quality) badges.push('<span class="pill info">' + esc(f.quality) + '</span>');
  if (f.source) badges.push('<span class="pill muted">' + esc(f.source) + '</span>');
  if (f.video_codec) badges.push('<span class="pill muted">' + esc(f.video_codec) + '</span>');
  badges.push('<span class="pill ' + (f.online_holders_count > 0 ? 'ok' : 'muted') + '">在线 ' + (f.online_holders_count || 0) + ' / ' + (f.total_holders_count || 0) + ' 节点</span>');
  badges.push('<span class="sub mono">' + fmtBytes(f.file_size) + '</span>');
  if (f.updated_at) {
    badges.push('<span class="sub" title="' + esc(fmtDateTime(f.updated_at)) + '">更新于 ' + esc(fmtRelativeTime(f.updated_at)) + '</span>');
  }
  const holders = (f.holders || []).map(h =>
    '<button type="button" class="holder-chip" title="点击查看节点详情 · 上传于 ' + esc(fmtDateTime(h.uploaded_at)) + '" onclick="openNodeDetail(\'' + esc(h.node_id) + '\',\'resources\')">' +
      '<span class="dot ' + (h.online ? 'on' : '') + '"></span>' +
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
      '<div class="md-hero-banner"><div class="md-hero-scrim" style="min-height:160px;display:flex;align-items:center;justify-content:space-between">' +
        '<div><h2 class="md-title" style="font-size:20px">正在加载影视详情...</h2><div style="margin-top:6px;opacity:.75" class="mono">TMDB #' + esc(mediaDetailState.tmdbId) + '</div></div>' +
        '<button type="button" class="nav-btn" onclick="closeMediaDetail()">关闭</button>' +
      '</div></div>';
    return;
  }
  if (mediaDetailState.error) {
    body.innerHTML =
      '<div class="modal-hd"><h2>加载失败</h2><button type="button" class="nav-btn" onclick="closeMediaDetail()">关闭</button></div>' +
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
  const bgPath = m.backdrop_path || m.poster_path;
  const bgUrl = bgPath ? (m.backdrop_path ? buildBackdropUrl(d.poster_base_url, bgPath) : buildPosterUrl(d.poster_base_url, bgPath)) : '';
  const posterHtml = posterUrl
    ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(m.title) + '" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id) + '</div>')
    : renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id);

  const tmdbHref = 'https://www.themoviedb.org/' + (isTv ? 'tv/' : 'movie/') + m.tmdb_id;
  const origPart = (m.original_title && m.original_title !== m.title) ? ('<span>' + esc(m.original_title) + '</span><span>·</span>') : '';
  const qualTags = (m.qualities || []).map(q => '<span class="md-fact-tag">' + esc(q) + '</span>').join('');
  const overviewText = m.overview
    ? esc(m.overview)
    : (!d.tmdb_configured ? '尚未配置 TMDB API Key，配置后可自动拉取中文简介、高清背景图与评分。' : '暂无 TMDB 中文简介。');

  const countSummary = isTv
    ? ((m.season_count || 0) + ' 季 · ' + (m.episode_count || 0) + ' 集 · ' + (m.file_count || 0) + ' 文件')
    : ((m.file_count || 0) + ' 个不同版本 (SHA1)');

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
    '<div class="md-hero-banner">' +
      (bgUrl ? '<div class="md-hero-backdrop" style="background-image:url(\'' + esc(bgUrl) + '\')"></div>' : '') +
      '<div class="md-hero-top-actions">' +
        '<button type="button" class="nav-btn" id="mdRefreshBtn" onclick="reloadMediaDetail()">刷新</button>' +
        '<button type="button" class="nav-btn" onclick="closeMediaDetail()">关闭</button>' +
      '</div>' +
      '<div class="md-hero-scrim">' +
        '<div class="md-hero-grid">' +
          '<div class="md-poster">' + posterHtml + '</div>' +
          '<div class="md-info">' +
            '<h2 class="md-title">' + esc(m.title) + (m.year ? ('<span class="md-year">(' + m.year + ')</span>') : '') + '</h2>' +
            '<div class="md-facts">' +
              '<span class="md-fact-tag">' + (isTv ? '剧集 TV' : '电影 MOVIE') + '</span>' +
              qualTags +
              origPart +
              '<a class="md-fact-link" href="' + esc(tmdbHref) + '" target="_blank" rel="noopener noreferrer">TMDB #' + m.tmdb_id + ' ↗</a>' +
            '</div>' +
            '<div class="md-score-row">' +
              '<div class="md-score-box">' +
                renderScoreRing(m.vote_average, 'lg') +
                '<div class="md-score-lbl">TMDB<br/>用户评分</div>' +
              '</div>' +
              '<div class="md-hero-pills">' +
                '<span class="md-hero-pill">片源 <strong>' + esc(countSummary) + '</strong></span>' +
                '<span class="md-hero-pill">体积 <strong>' + fmtBytes(m.total_size || 0) + '</strong></span>' +
                '<span class="md-hero-pill">在线文件 <strong>' + (m.online_files || 0) + ' / ' + (m.file_count || 0) + '</strong></span>' +
                '<span class="md-hero-pill">共享节点 <strong>' + (m.online_holders || 0) + ' / ' + (m.total_holders || 0) + '</strong></span>' +
              '</div>' +
            '</div>' +
            '<div class="md-overview-title">剧情简介</div>' +
            '<p class="md-overview">' + overviewText + '</p>' +
          '</div>' +
        '</div>' +
      '</div>' +
    '</div>' +
    '<div class="md-content">' + contentHtml + '</div>';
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
  dotEl.className = 'dot ' + (n && n.online ? 'on' : '');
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

/* ---- Resources Tab Renderer (TMDB Official Style Poster Wall + File List) ---- */
function renderResourcesPanel() {
  const useListMode = resState.view === 'list' || resState.mediaType === 'unmatched';
  const unmatchedLabel = resState.unmatchedCount > 0 ? ('未识别 (' + resState.unmatchedCount + ')') : '未识别';
  const heading = useListMode
    ? (resState.mediaType === 'unmatched' ? '未识别 TMDB 文件' : '片库文件明细')
    : (resState.q ? ('搜索结果：「' + resState.q + '」') : '热门共享片库');

  const sectionBarHtml =
    '<div class="section-bar">' +
      '<div class="section-left">' +
        '<h2 class="section-title">' + esc(heading) + '</h2>' +
        '<div class="tmdb-pill-group">' +
          '<button type="button" class="' + (resState.mediaType === 'all' ? 'active' : '') + '" onclick="setResMediaType(\'all\')"><span>全部</span></button>' +
          '<button type="button" class="' + (resState.mediaType === 'movie' ? 'active' : '') + '" onclick="setResMediaType(\'movie\')"><span>电影</span></button>' +
          '<button type="button" class="' + (resState.mediaType === 'tv' ? 'active' : '') + '" onclick="setResMediaType(\'tv\')"><span>剧集</span></button>' +
          '<button type="button" class="' + (resState.mediaType === 'unmatched' ? 'active' : '') + '" onclick="setResMediaType(\'unmatched\')"><span>' + esc(unmatchedLabel) + '</span></button>' +
        '</div>' +
      '</div>' +
      '<div class="section-right">' +
        '<div class="tmdb-pill-group">' +
          '<button type="button" class="' + (resState.view === 'wall' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'wall\')"><span>海报墙</span></button>' +
          '<button type="button" class="' + (resState.view === 'list' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'list\')"><span>文件表</span></button>' +
        '</div>' +
        '<label class="check-pill ' + (resState.onlineOnly ? 'on' : '') + '"><input type="checkbox" ' + (resState.onlineOnly ? 'checked' : '') + ' onchange="setResOnlineOnly(this.checked)" /> 仅看在线</label>' +
        (!useListMode ? (
          '<select class="sort-select" onchange="setResSort(this.value)" title="排序方式">' +
            '<option value="updated"' + (resState.sort === 'updated' ? ' selected' : '') + '>最新入池</option>' +
            '<option value="holders"' + (resState.sort === 'holders' ? ' selected' : '') + '>持有最多</option>' +
            '<option value="files"' + (resState.sort === 'files' ? ' selected' : '') + '>文件最多</option>' +
            '<option value="size"' + (resState.sort === 'size' ? ' selected' : '') + '>体积最大</option>' +
            '<option value="year"' + (resState.sort === 'year' ? ' selected' : '') + '>上映年份</option>' +
            '<option value="rating"' + (resState.sort === 'rating' ? ' selected' : '') + '>TMDB 评分</option>' +
          '</select>'
        ) : '') +
      '</div>' +
    '</div>';

  let bannerHtml = '';
  if (!useListMode && !resState.loading && !resState.error) {
    if (!resState.tmdbConfigured && !(resState.wallItems || []).some(x => x.poster_path)) {
      bannerHtml = '<div class="wall-banner warn">' +
        '<span>尚未配置 TMDB API Key，当前以默认封面展示。配置后将自动拉取并本地缓存海报、评分与中文简介。</span>' +
        '<button type="button" class="sm primary" onclick="openTmdbModal()">配置 TMDB</button>' +
      '</div>';
    } else if (resState.tmdbConfigured && resState.pendingMetadata > 0) {
      bannerHtml = '<div class="wall-banner">' +
        '<span>正在后台补全本页 ' + resState.pendingMetadata + ' 部作品的 TMDB 海报与评分，稍后自动刷新...</span>' +
        '<button type="button" class="sm" onclick="loadResourcesTab()">立即刷新</button>' +
      '</div>';
    }
  }

  if (resState.error) {
    return sectionBarHtml + '<div class="msg show err">' + esc(resState.error) + '</div>';
  }
  if (resState.loading) {
    return sectionBarHtml + '<div class="empty-box">正在加载片库数据...</div>';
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
        '<td>' + (r.quality ? '<span class="pill info">' + esc(r.quality) + '</span> ' : '') + fmtBytes(r.file_size) + '</td>' +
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
    return sectionBarHtml +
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
      : '暂无符合条件的影视作品';
    return sectionBarHtml + bannerHtml + '<div class="empty-box">' + emptyHint + '</div>';
  }

  const cardsHtml = items.map(item => {
    const isTv = item.media_type === 'tv';
    const posterUrl = buildPosterUrl(resState.posterBaseUrl, item.poster_path);
    const imgHtml = posterUrl
      ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(item.title) + '" loading="lazy" decoding="async" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id) + '</div>')
      : renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id);
    const rightBadge = isTv
      ? ((item.season_count ? (item.season_count + '季 ') : '') + (item.episode_count > 0 ? (item.episode_count + '集') : (item.file_count + '文件')))
      : (item.file_count + ' 版本');
    const qTags = (item.qualities || []).slice(0, 2).map(q => '<span class="qual-chip">' + esc(q) + '</span>').join('');
    const subParts = [];
    if (item.year) subParts.push(String(item.year));
    subParts.push(fmtBytes(item.total_size || 0));
    if (isTv && item.file_count > item.episode_count) subParts.push(item.file_count + ' 文件');

    const onlineLabel = item.online_holders > 0
      ? ('<span class="online-pill-mini"><span class="dot on" style="margin-right:0;width:7px;height:7px"></span>在线 ' + item.online_holders + '/' + (item.total_holders || 0) + '</span>')
      : ('<span class="online-pill-mini off"><span class="dot" style="margin-right:0;width:7px;height:7px"></span>离线 · ' + (item.total_holders || 0) + ' 节点</span>');

    return '<article class="poster-card" onclick="openMediaDetail(\'' + esc(item.media_type) + '\',' + Number(item.tmdb_id) + ')">' +
      '<div class="poster-media">' +
        imgHtml +
        '<div class="poster-top-tags">' +
          '<span class="poster-badge">' + (isTv ? '剧集' : '电影') + '</span>' +
          '<span class="poster-badge">' + esc(rightBadge) + '</span>' +
        '</div>' +
        (qTags ? ('<div class="poster-qual-bar">' + qTags + '</div>') : '') +
      '</div>' +
      '<div class="score-ring-wrap">' + renderScoreRing(item.vote_average, '') + '</div>' +
      '<div class="card-body">' +
        '<div class="card-title" title="' + esc(item.title) + '">' + esc(item.title) + '</div>' +
        '<div class="card-sub">' + esc(subParts.join(' · ')) + '</div>' +
        '<div class="card-foot">' +
          onlineLabel +
          '<span>' + (item.online_files || 0) + '/' + (item.file_count || 0) + ' 可用</span>' +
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

  return sectionBarHtml + bannerHtml + '<div class="poster-grid">' + cardsHtml + '</div>' + pagerHtml;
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
      '<div class="section-bar"><div class="section-left"><h2 class="section-title">成员节点审批与管理</h2></div><div class="section-right"><button id="checkNodesBtn" class="primary" onclick="checkNodesNow()">立即检测在线</button></div></div>' +
      '<div class="card"><div class="panel-bar">' +
        '<div class="sub">自动在线检测：<strong>' + esc(intervalText) + '</strong> · 上次检测：' + esc(lastCheckText) + ' · 点击节点名称查看协助/请求明细</div>' +
      '</div>' +
      '<div class="table-wrap"><table><thead><tr><th>节点名称 / ID</th><th>状态</th><th>最近在线</th><th>已上传资源</th><th>申请备注</th><th>协助 / 请求</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="7" class="sub">暂无节点</td></tr>') + '</tbody></table></div></div>';
  } else if (currentTab === 'invites') {
    const rows = cache.invites.map(inv => '<tr>' +
      '<td class="mono">' + esc(inv.code) + '</td>' +
      '<td>' + esc(inv.note || '-') + '</td>' +
      '<td>' + inv.used_count + ' / ' + inv.max_uses + '</td>' +
      '<td><span class="pill ' + (inv.revoked ? 'revoked' : 'approved') + '">' + (inv.revoked ? '已吊销' : '有效') + '</span></td>' +
      '<td>' + (!inv.revoked ? '<button class="sm danger" onclick="revokeInvite(\'' + esc(inv.code) + '\')">吊销</button>' : '-') + '</td></tr>').join('');
    panel.innerHTML =
      '<div class="section-bar"><div class="section-left"><h2 class="section-title">一次性邀请码</h2></div></div>' +
      '<div class="card"><div style="display:flex;gap:8px;margin-bottom:16px;flex-wrap:wrap">' +
        '<input id="invNote" placeholder="备注（如：发给朋友A）" style="width:260px" />' +
        '<input id="invUses" type="number" value="1" min="1" max="50" style="width:90px" />' +
        '<button class="tmdb-grad" onclick="createInvite()">生成邀请码</button></div>' +
        '<div class="table-wrap"><table><thead><tr><th>邀请码</th><th>备注</th><th>使用次数</th><th>状态</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无邀请码</td></tr>') + '</tbody></table></div></div>';
  } else {
    const rows = cache.audits.map(a => '<tr>' +
      '<td title="' + esc(fmtDateTime(a.created_at)) + '"><div>' + esc(fmtRelativeTime(a.created_at)) + '</div><div class="sub mono">' + esc(a.request_id) + '</div></td>' +
      '<td>' + renderPeerNode(a.requester_node_id, a.requester_node_name) + '<div class="sub">↓ 请求协助</div>' + renderPeerNode(a.holder_node_id, a.holder_node_name) + '</td>' +
      '<td>' + renderAuditResource(a) + '</td>' +
      '<td><span class="pill ' + esc(a.status) + '">' + esc(a.status) + (a.error_code ? (' · ' + esc(a.error_code)) : '') + '</span></td>' +
      '<td class="mono">' + (a.latency_ms || 0) + ' ms</td></tr>').join('');
    panel.innerHTML =
      '<div class="section-bar"><div class="section-left"><h2 class="section-title">算签中转审计</h2></div></div>' +
      '<div class="card"><div class="table-wrap"><table><thead><tr><th>时间 / Request ID</th><th>请求 → 协助节点</th><th>资源</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无审计记录</td></tr>') + '</tbody></table></div></div>';
  }
}
refreshAll();
</script>
</body>
</html>`
