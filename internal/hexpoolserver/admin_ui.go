package hexpoolserver

const adminLoginHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>管理员登录</title>
<style>
  :root {
    --bg: #0b0e14; --panel: #131822; --panel-2: #192130; --border: #263145;
    --text: #e6edf7; --muted: #8b9bb4; --accent: #38bdf8; --bad: #ef4444;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0; min-height: 100vh; display: flex; align-items: center; justify-content: center;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
    background: var(--bg); color: var(--text); padding: 20px;
  }
  .login-card {
    width: 100%; max-width: 360px; background: var(--panel); border: 1px solid var(--border);
    border-radius: 12px; padding: 28px 24px; box-shadow: 0 18px 40px rgba(0,0,0,.35);
  }
  h1 { margin: 0 0 6px; font-size: 18px; font-weight: 600; }
  .desc { margin: 0 0 20px; color: var(--muted); font-size: 13px; }
  label { display: block; font-size: 12px; color: var(--muted); margin-bottom: 6px; }
  input {
    width: 100%; font-size: 14px; border-radius: 8px; border: 1px solid var(--border);
    background: var(--panel-2); color: var(--text); padding: 10px 12px; margin-bottom: 14px;
    outline: none;
  }
  input:focus { border-color: var(--accent); }
  button {
    width: 100%; font-size: 14px; font-weight: 600; border-radius: 8px; border: 1px solid #0ea5e9;
    background: #0284c7; color: #fff; padding: 10px 12px; cursor: pointer;
  }
  button:disabled { opacity: .6; cursor: not-allowed; }
  .err {
    margin-bottom: 14px; padding: 9px 11px; border-radius: 8px; font-size: 13px;
    background: rgba(239,68,68,.12); border: 1px solid rgba(239,68,68,.4); color: #fca5a5;
    display: none;
  }
  .err.show { display: block; }
</style>
</head>
<body>
<form class="login-card" id="loginForm" autocomplete="on">
  <h1>私密网关登录</h1>
  <p class="desc">请输入管理员账号与密码以继续访问控制台。</p>
  <div id="err" class="err"></div>
  <label for="username">用户名</label>
  <input id="username" name="username" type="text" value="admin" required autocomplete="username" />
  <label for="password">密码</label>
  <input id="password" name="password" type="password" required autocomplete="current-password" autofocus />
  <button id="submitBtn" type="submit">登录</button>
</form>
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
    --bg: #0b0e14; --panel: #131822; --panel-2: #192130; --panel-3: #1f293b; --border: #263145;
    --text: #e6edf7; --muted: #8b9bb4; --accent: #38bdf8; --good: #22c55e; --warn: #f59e0b; --bad: #ef4444;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: var(--bg); color: var(--text); }
  .wrap { max-width: 1200px; margin: 0 auto; padding: 24px 20px 64px; }
  header { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 20px; border-bottom: 1px solid var(--border); padding-bottom: 16px; }
  h1 { margin: 0; font-size: 20px; font-weight: 600; display: flex; align-items: center; gap: 8px; }
  .badge { font-size: 11px; padding: 2px 8px; border-radius: 999px; background: rgba(56,189,248,.14); color: var(--accent); border: 1px solid rgba(56,189,248,.35); }
  .toolbar { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .user-tag { font-size: 12px; color: var(--muted); padding: 6px 10px; border-radius: 6px; background: var(--panel); border: 1px solid var(--border); }
  input, select, button { font-size: 13px; border-radius: 6px; border: 1px solid var(--border); background: var(--panel-2); color: var(--text); padding: 7px 10px; }
  input:focus, select:focus { outline: none; border-color: var(--accent); }
  button { cursor: pointer; font-weight: 500; }
  button:hover:not(:disabled) { border-color: #3a4a68; }
  button.primary { background: #0284c7; border-color: #0ea5e9; color: #fff; }
  button.primary:hover:not(:disabled) { background: #0369a1; }
  button.good { background: #15803d; border-color: #22c55e; color: #fff; }
  button.danger { background: #991b1b; border-color: #ef4444; color: #fff; }
  button.ghost { background: transparent; border-color: var(--border); color: var(--muted); }
  button.ghost:hover:not(:disabled) { color: var(--text); background: var(--panel-2); }
  button.sm { font-size: 12px; padding: 4px 9px; }
  button:disabled { opacity: .5; cursor: not-allowed; }
  .stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 12px; margin-bottom: 20px; }
  .stat { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 14px; }
  .stat .k { color: var(--muted); font-size: 12px; }
  .stat .v { font-size: 24px; font-weight: 700; margin-top: 6px; }
  .stat .s { color: var(--muted); font-size: 11px; margin-top: 4px; }
  .tabs { display: flex; gap: 8px; margin-bottom: 14px; flex-wrap: wrap; }
  .tab { background: var(--panel); border: 1px solid var(--border); padding: 8px 14px; border-radius: 8px; color: var(--muted); cursor: pointer; user-select: none; }
  .tab.active { background: var(--panel-2); color: var(--text); border-color: var(--accent); }
  .card { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 16px; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { text-align: left; padding: 10px 8px; border-bottom: 1px solid var(--border); vertical-align: middle; }
  th { color: var(--muted); font-weight: 500; }
  .pill { display: inline-flex; align-items: center; gap: 4px; padding: 2px 8px; border-radius: 999px; font-size: 11px; white-space: nowrap; }
  .pill.approved, .pill.ok { background: rgba(34,197,94,.16); color: #4ade80; }
  .pill.pending, .pill.warn { background: rgba(245,158,11,.16); color: #fbbf24; }
  .pill.rejected, .pill.revoked, .pill.failed { background: rgba(239,68,68,.16); color: #f87171; }
  .pill.info { background: rgba(56,189,248,.14); color: #7dd3fc; border: 1px solid rgba(56,189,248,.28); }
  .pill.muted { background: rgba(148,163,184,.14); color: #cbd5e1; }
  .dot { display: inline-block; width: 8px; height: 8px; border-radius: 50%; margin-right: 6px; background: #64748b; flex-shrink: 0; }
  .dot.on { background: var(--good); box-shadow: 0 0 6px var(--good); }
  .msg { margin-bottom: 14px; padding: 10px 12px; border-radius: 8px; font-size: 13px; display: none; }
  .msg.show { display: block; }
  .msg.ok { background: rgba(34,197,94,.12); border: 1px solid rgba(34,197,94,.4); color: #86efac; }
  .msg.err { background: rgba(239,68,68,.12); border: 1px solid rgba(239,68,68,.4); color: #fca5a5; }
  .row-actions { display: flex; gap: 6px; flex-wrap: wrap; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; }
  .sub { color: var(--muted); font-size: 12px; }
  .online-text { color: #4ade80; font-weight: 500; }
  .panel-bar { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; margin-bottom: 12px; padding-bottom: 10px; border-bottom: 1px solid var(--border); }
  .modal-bg { position: fixed; inset: 0; background: rgba(0,0,0,.68); backdrop-filter: blur(2px); display: none; align-items: center; justify-content: center; padding: 16px; z-index: 100; }
  .modal-bg.show { display: flex; }
  #nodeDetailModal { z-index: 120; }
  #tmdbModal { z-index: 130; }
  .modal { width: 100%; max-width: 420px; background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 20px; box-shadow: 0 22px 54px rgba(0,0,0,.55); }
  .modal.modal-lg { max-width: 960px; max-height: 88vh; display: flex; flex-direction: column; padding: 0; overflow: hidden; }
  .modal-hd { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 15px 20px; border-bottom: 1px solid var(--border); flex-wrap: wrap; }
  .modal-hd-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; min-width: 0; }
  .modal-hd h2 { margin: 0; font-size: 16px; }
  .modal-body { padding: 16px 20px 22px; overflow-y: auto; flex: 1; }
  .detail-stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap: 10px; margin-bottom: 16px; }
  .detail-stat { background: var(--panel-2); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; }
  .detail-stat .k { color: var(--muted); font-size: 11px; }
  .detail-stat .v { font-size: 16px; font-weight: 600; margin-top: 4px; }
  .link-btn { background: none; border: none; padding: 0; color: var(--text); font: inherit; text-align: left; cursor: pointer; display: inline-flex; align-items: center; }
  .link-btn:hover { color: var(--accent); text-decoration: underline; }
  .table-wrap { overflow-x: auto; }
  .modal h2 { margin: 0 0 12px; font-size: 16px; }
  .modal label.fld { display: block; font-size: 12px; color: var(--muted); margin: 10px 0 5px; }
  .modal input:not([type=checkbox]) { width: 100%; margin-bottom: 4px; }
  .modal-actions { display: flex; gap: 8px; justify-content: flex-end; margin-top: 14px; flex-wrap: wrap; }
  .check-line { display: inline-flex; align-items: center; gap: 6px; font-size: 12px; color: var(--muted); cursor: pointer; user-select: none; }
  .check-line input[type=checkbox] { width: auto; margin: 0; accent-color: var(--accent); }

  /* ---- Media Wall Toolbar & Segmented Controls ---- */
  .wall-toolbar { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; margin-bottom: 14px; padding-bottom: 12px; border-bottom: 1px solid var(--border); }
  .seg { display: inline-flex; background: var(--bg); border: 1px solid var(--border); border-radius: 8px; padding: 2px; gap: 2px; }
  .seg button { border: none; background: transparent; color: var(--muted); padding: 5px 11px; border-radius: 6px; font-size: 12px; }
  .seg button.active { background: var(--panel-3); color: var(--text); }
  .search-wrap { display: flex; align-items: center; gap: 6px; flex: 1; min-width: 210px; max-width: 340px; }
  .search-wrap input { flex: 1; min-width: 0; }
  .wall-banner { display: flex; align-items: center; justify-content: space-between; gap: 10px; flex-wrap: wrap; margin-bottom: 14px; padding: 9px 12px; border-radius: 8px; font-size: 12px; background: rgba(56,189,248,.08); border: 1px solid rgba(56,189,248,.25); color: #bae6fd; }
  .wall-banner.warn { background: rgba(245,158,11,.08); border-color: rgba(245,158,11,.3); color: #fde68a; }

  /* ---- 2:3 Cinematic Poster Wall Grid ---- */
  .poster-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(156px, 1fr)); gap: 16px; }
  .poster-card { display: flex; flex-direction: column; cursor: pointer; min-width: 0; }
  .poster-box {
    position: relative; width: 100%; aspect-ratio: 2 / 3; border-radius: 12px; overflow: hidden;
    border: 1px solid var(--border); background: linear-gradient(155deg, #1b2436 0%, #101622 65%, #172033 100%);
    box-shadow: 0 8px 20px rgba(0,0,0,.32); transition: transform .18s ease, border-color .18s ease, box-shadow .18s ease;
  }
  .poster-card:hover .poster-box { transform: translateY(-3px); border-color: rgba(56,189,248,.65); box-shadow: 0 14px 28px rgba(0,0,0,.45); }
  .poster-box img { width: 100%; height: 100%; object-fit: cover; display: block; transition: transform .25s ease; }
  .poster-card:hover .poster-box img { transform: scale(1.04); }
  .poster-fallback {
    position: absolute; inset: 0; display: flex; flex-direction: column; align-items: center; justify-content: center;
    padding: 16px; text-align: center; gap: 8px;
    background: radial-gradient(circle at 20% 20%, rgba(56,189,248,.22), transparent 55%), linear-gradient(155deg, #1b2538 0%, #101521 100%);
  }
  .poster-fallback.tv {
    background: radial-gradient(circle at 20% 20%, rgba(168,85,247,.22), transparent 55%), linear-gradient(155deg, #211c36 0%, #111521 100%);
  }
  .poster-fallback-icon { font-size: 26px; opacity: .78; }
  .poster-fallback-title { font-size: 13px; font-weight: 600; color: #e2e8f0; display: -webkit-box; -webkit-line-clamp: 3; -webkit-box-orient: vertical; overflow: hidden; word-break: break-word; }
  .poster-top-left, .poster-top-right {
    position: absolute; top: 8px; z-index: 2; display: inline-flex; align-items: center; gap: 5px;
    padding: 3px 8px; border-radius: 999px; font-size: 10.5px; font-weight: 600;
    background: rgba(11,14,20,.72); border: 1px solid rgba(255,255,255,.14); color: #f8fafc;
    backdrop-filter: blur(6px);
  }
  .poster-top-left { left: 8px; }
  .poster-top-right { right: 8px; font-variant-numeric: tabular-nums; }
  .poster-scrim {
    position: absolute; left: 0; right: 0; bottom: 0; z-index: 2; padding: 26px 8px 8px;
    background: linear-gradient(to top, rgba(6,9,14,.92) 0%, rgba(6,9,14,.52) 55%, transparent 100%);
    display: flex; align-items: flex-end; justify-content: space-between; gap: 6px;
  }
  .poster-tags { display: flex; flex-wrap: wrap; gap: 4px; align-items: center; }
  .poster-chip {
    font-size: 10px; font-weight: 600; padding: 1px 6px; border-radius: 4px;
    background: rgba(255,255,255,.14); color: #f1f5f9; backdrop-filter: blur(4px);
  }
  .poster-chip.online { background: rgba(34,197,94,.24); color: #86efac; }
  .poster-chip.offline { background: rgba(100,116,139,.3); color: #cbd5e1; }
  .poster-rating { font-size: 11px; font-weight: 700; color: #fbbf24; white-space: nowrap; text-shadow: 0 1px 3px rgba(0,0,0,.8); }
  .poster-cap { margin-top: 8px; min-width: 0; }
  .poster-title { font-size: 13.5px; font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; color: var(--text); }
  .poster-meta { margin-top: 3px; display: flex; align-items: center; justify-content: space-between; gap: 6px; font-size: 11.5px; color: var(--muted); font-variant-numeric: tabular-nums; }
  .pager { display: flex; align-items: center; justify-content: space-between; gap: 10px; margin-top: 16px; padding-top: 12px; border-top: 1px solid var(--border); flex-wrap: wrap; }
  .empty-box { padding: 42px 16px; text-align: center; color: var(--muted); font-size: 13px; border: 1px dashed var(--border); border-radius: 10px; }

  /* ---- Media Detail Modal ---- */
  .md-hero { display: flex; gap: 18px; margin-bottom: 18px; align-items: flex-start; }
  .md-poster { width: 132px; flex-shrink: 0; aspect-ratio: 2 / 3; border-radius: 10px; overflow: hidden; border: 1px solid var(--border); position: relative; background: var(--panel-2); }
  .md-poster img { width: 100%; height: 100%; object-fit: cover; display: block; }
  .md-info { flex: 1; min-width: 0; }
  .md-title-row { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  .md-title { margin: 0; font-size: 20px; font-weight: 700; }
  .md-orig { margin-top: 4px; color: var(--muted); font-size: 12.5px; }
  .md-overview { margin: 10px 0 12px; font-size: 12.5px; line-height: 1.55; color: #cbd5e1; max-height: 82px; overflow-y: auto; }
  .md-section-hd { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin: 14px 0 10px; flex-wrap: wrap; }
  .md-section-hd h3 { margin: 0; font-size: 14px; font-weight: 600; }
  .ver-list { display: flex; flex-direction: column; gap: 8px; }
  .ver-item { background: var(--panel-2); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; }
  .ver-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 10px; flex-wrap: wrap; }
  .ver-name { font-size: 13px; font-weight: 500; word-break: break-all; color: var(--text); }
  .ver-badges { display: flex; flex-wrap: wrap; gap: 5px; margin-top: 6px; align-items: center; }
  .holders-row { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; margin-top: 8px; padding-top: 8px; border-top: 1px dashed rgba(255,255,255,.08); }
  .holder-chip {
    display: inline-flex; align-items: center; gap: 5px; padding: 3px 9px; border-radius: 999px;
    font-size: 11.5px; background: var(--panel); border: 1px solid var(--border); color: var(--text); cursor: pointer;
  }
  .holder-chip:hover { border-color: var(--accent); color: var(--accent); }
  .holder-chip .dot { margin-right: 0; width: 7px; height: 7px; }
  .ep-card { background: rgba(25,33,48,.55); border: 1px solid var(--border); border-radius: 10px; margin-bottom: 10px; overflow: hidden; }
  .ep-hd { display: flex; align-items: center; justify-content: space-between; gap: 10px; padding: 10px 12px; background: var(--panel-2); border-bottom: 1px solid var(--border); flex-wrap: wrap; }
  .ep-body { padding: 10px 12px; display: flex; flex-direction: column; gap: 8px; }
  .tmdb-stat-box { background: var(--panel-2); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; margin-top: 10px; font-size: 12px; color: var(--muted); display: flex; flex-wrap: wrap; gap: 12px; }
  .tmdb-stat-box strong { color: var(--text); }
  @media (max-width: 640px) {
    .poster-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 12px; }
    .md-hero { flex-direction: column; }
    .md-poster { width: 108px; }
  }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <h1>HexPool 私密网关 <span class="badge">审批制 · 零 Cookie 中转</span></h1>
    <div class="toolbar">
      <span class="user-tag" id="userTag">管理员</span>
      <button class="primary" onclick="refreshAll()">刷新</button>
      <button onclick="openTmdbModal()">TMDB 设置</button>
      <button onclick="openPwdModal()">修改密码</button>
      <button class="danger" onclick="logout()">退出登录</button>
    </div>
  </header>
  <div id="msg" class="msg"></div>
  <div class="stats" id="stats">
    <div class="stat"><div class="k">待审批节点</div><div class="v" id="sPending">-</div></div>
    <div class="stat"><div class="k">已批准 / 在线节点</div><div class="v" id="sNodes">-</div></div>
    <div class="stat"><div class="k">共享资源总数</div><div class="v" id="sRes">-</div><div class="s" id="sResSub"></div></div>
    <div class="stat"><div class="k">持有人副本记录</div><div class="v" id="sHolders">-</div></div>
  </div>
  <div class="tabs">
    <div class="tab active" data-tab="nodes" onclick="switchTab('nodes')">节点审批与管理</div>
    <div class="tab" data-tab="invites" onclick="switchTab('invites')">一次性邀请码</div>
    <div class="tab" data-tab="resources" onclick="switchTab('resources')">资源库（海报墙）</div>
    <div class="tab" data-tab="audits" onclick="switchTab('audits')">算签中转审计</div>
  </div>
  <div id="panel" class="card">正在加载网关数据...</div>
</div>

<!-- Change Password Modal -->
<div class="modal-bg" id="pwdModal" onclick="if(event.target===this)closePwdModal()">
  <form class="modal" id="pwdForm">
    <h2>修改管理员密码</h2>
    <input id="oldPwd" type="password" placeholder="原密码" required autocomplete="current-password" />
    <input id="newPwd" type="password" placeholder="新密码（至少 8 位）" required minlength="8" autocomplete="new-password" />
    <input id="newPwd2" type="password" placeholder="再次输入新密码" required minlength="8" autocomplete="new-password" />
    <div class="modal-actions">
      <button type="button" onclick="closePwdModal()">取消</button>
      <button class="primary" type="submit">保存密码</button>
    </div>
  </form>
</div>

<!-- TMDB Settings Modal -->
<div class="modal-bg" id="tmdbModal" onclick="if(event.target===this)closeTmdbModal()">
  <form class="modal" id="tmdbForm" style="max-width:480px">
    <h2>TMDB 海报墙设置</h2>
    <div class="sub">配置 TMDB API Key（支持 v3 Key 或 v4 Read Access Token）后，网关将自动在后台拉取并本地缓存作品海报、中文片名、评分与简介。</div>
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
    <div id="tmdbModalMsg" class="msg" style="margin:10px 0 0"></div>
    <div class="modal-actions">
      <button type="button" id="tmdbTestBtn" onclick="testTmdbSettings()">测试连接</button>
      <button type="button" id="tmdbSyncBtn" onclick="syncTmdbNow()">立即补全海报</button>
      <span style="flex:1"></span>
      <button type="button" onclick="closeTmdbModal()">关闭</button>
      <button class="primary" type="submit" id="tmdbSaveBtn">保存设置</button>
    </div>
  </form>
</div>

<!-- Media Wall Detail Modal -->
<div class="modal-bg" id="mediaDetailModal" onclick="if(event.target===this)closeMediaDetail()">
  <div class="modal modal-lg" role="dialog" aria-modal="true" aria-labelledby="mdModalTitle">
    <div class="modal-hd">
      <div class="modal-hd-title">
        <h2 id="mdModalTitle">影视详情</h2>
        <span id="mdModalSub" class="sub mono"></span>
      </div>
      <div class="row-actions">
        <button id="mdRefreshBtn" onclick="reloadMediaDetail()">刷新</button>
        <button onclick="closeMediaDetail()">关闭</button>
      </div>
    </div>
    <div class="modal-body" id="mdBody">正在加载影视详情...</div>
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
        <button id="ndRefreshBtn" onclick="reloadNodeDetail()">刷新</button>
        <button onclick="closeNodeDetail()">关闭</button>
      </div>
    </div>
    <div class="modal-body" id="ndBody">正在加载节点详情...</div>
  </div>
</div>

<script>
let currentTab = 'nodes';
let cache = { overview: null, nodes: [], invites: [], audits: [] };
let detailState = { nodeId: '', tab: 'assisted', data: null, loading: false, error: '' };
let resState = {
  view: 'wall', // 'wall' | 'list'
  mediaType: 'all', // 'all' | 'movie' | 'tv' | 'unmatched'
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
  document.querySelectorAll('.tab').forEach(el => el.classList.toggle('active', el.dataset.tab === t));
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
    document.getElementById('userTag').textContent = '当前登录: ' + (me.username || 'admin');
    cache = { overview: ov, nodes: nodes.items || [], invites: invites.items || [], audits: audits.items || [] };
    document.getElementById('sPending').textContent = ov.pending_nodes ?? 0;
    document.getElementById('sNodes').textContent = (ov.approved_nodes ?? 0) + ' / ' + (ov.online_nodes ?? 0);
    document.getElementById('sRes').textContent = ov.total_resources ?? 0;
    const subParts = [];
    if (typeof ov.total_titles === 'number') subParts.push('影视 ' + ov.total_titles + ' 部');
    if (ov.unmatched_resources > 0) subParts.push('未识别 ' + ov.unmatched_resources);
    document.getElementById('sResSub').textContent = subParts.join(' · ');
    document.getElementById('sHolders').textContent = ov.total_holders ?? 0;
    resState.unmatchedCount = ov.unmatched_resources || 0;
    showMsg('网关数据已同步', true);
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
  if (mt !== 'unmatched' && resState.view === 'wall') {
    // stay in wall
  }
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
function submitResSearch() {
  const el = document.getElementById('resSearchInput');
  resState.q = el ? el.value.trim() : '';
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

/* ---- Media Detail Modal ---- */
function buildPosterUrl(base, path) {
  if (!path) return '';
  const cleanBase = String(base || 'https://image.tmdb.org/t/p/w342').replace(/\/+$/, '');
  const cleanPath = String(path).startsWith('/') ? String(path) : ('/' + String(path));
  return cleanBase + cleanPath;
}
function renderPosterFallbackHTML(mediaType, title, tmdbId) {
  const isTv = mediaType === 'tv';
  return '<div class="poster-fallback ' + (isTv ? 'tv' : '') + '">' +
    '<div class="poster-fallback-icon">' + (isTv ? '📺' : '🎬') + '</div>' +
    '<div class="poster-fallback-title">' + esc(title || ('TMDB #' + tmdbId)) + '</div>' +
    (tmdbId ? '<div class="sub mono">TMDB #' + esc(tmdbId) + '</div>' : '') +
  '</div>';
}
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
  return '<div class="ver-item">' +
    '<div class="ver-top">' +
      '<div style="min-width:0;flex:1">' +
        '<div class="ver-name">' + esc(f.file_name) + '</div>' +
        '<div class="ver-badges">' + badges.join('') + '</div>' +
      '</div>' +
      '<div class="row-actions">' +
        '<button type="button" class="sm ghost mono" title="点击复制完整 SHA1: ' + esc(f.sha1) + '" onclick="copySha1(\'' + esc(f.sha1) + '\')">' + esc(String(f.sha1 || '').slice(0, 10)) + '… 复制</button>' +
      '</div>' +
    '</div>' +
    '<div class="holders-row"><span class="sub">持有节点：</span>' + (holders || '<span class="sub">暂无节点</span>') + '</div>' +
  '</div>';
}
function renderMediaDetailModal() {
  const modal = document.getElementById('mediaDetailModal');
  const body = document.getElementById('mdBody');
  const titleEl = document.getElementById('mdModalTitle');
  const subEl = document.getElementById('mdModalSub');
  if (!mediaDetailState.tmdbId) {
    modal.className = 'modal-bg';
    return;
  }
  modal.className = 'modal-bg show';
  if (mediaDetailState.loading && !mediaDetailState.data) {
    titleEl.textContent = '加载影视详情...';
    subEl.textContent = 'TMDB #' + mediaDetailState.tmdbId;
    body.innerHTML = '<div class="sub">正在加载作品版本与节点分布...</div>';
    return;
  }
  if (mediaDetailState.error) {
    titleEl.textContent = '加载失败';
    body.innerHTML = '<div class="msg show err">' + esc(mediaDetailState.error) + '</div>';
    return;
  }
  const d = mediaDetailState.data;
  if (!d || !d.media) {
    body.innerHTML = '<div class="sub">暂无数据</div>';
    return;
  }
  const m = d.media;
  const isTv = m.media_type === 'tv';
  titleEl.textContent = m.title || ('TMDB #' + m.tmdb_id);
  subEl.textContent = (isTv ? '剧集' : '电影') + ' · TMDB #' + m.tmdb_id;

  const posterUrl = buildPosterUrl(d.poster_base_url, m.poster_path);
  const posterHtml = posterUrl
    ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(m.title) + '" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id) + '</div>')
    : renderPosterFallbackHTML(m.media_type, m.title, m.tmdb_id);

  const tmdbHref = 'https://www.themoviedb.org/' + (isTv ? 'tv/' : 'movie/') + m.tmdb_id;
  const ratingBadge = m.vote_average > 0 ? '<span class="pill warn">★ ' + Number(m.vote_average).toFixed(1) + '</span>' : '';
  const origLine = (m.original_title && m.original_title !== m.title) ? '<div class="md-orig">' + esc(m.original_title) + '</div>' : '';
  const overviewHtml = m.overview
    ? '<div class="md-overview">' + esc(m.overview) + '</div>'
    : (!d.tmdb_configured ? '<div class="md-overview sub">尚未配置 TMDB API Key，配置后可显示完整海报、简介与评分。</div>' : '<div class="md-overview sub">暂无 TMDB 中文简介</div>');

  const qualStr = (m.qualities && m.qualities.length) ? m.qualities.join(' / ') : '未标画质';
  const statsHtml =
    '<div class="detail-stats">' +
      '<div class="detail-stat"><div class="k">' + (isTv ? '季 / 集 / 文件' : '不同版本数（SHA1）') + '</div><div class="v">' +
        (isTv ? ((m.season_count || 0) + ' 季 · ' + (m.episode_count || 0) + ' 集') : ((m.file_count || 0) + ' 个版本')) +
      '</div><div class="sub">' + (isTv ? ('共 ' + (m.file_count || 0) + ' 个唯一文件') : esc(qualStr)) + '</div></div>' +
      '<div class="detail-stat"><div class="k">去重总体积</div><div class="v">' + fmtBytes(m.total_size || 0) + '</div><div class="sub">' + esc(qualStr) + '</div></div>' +
      '<div class="detail-stat"><div class="k">在线可用文件</div><div class="v">' + (m.online_files || 0) + ' / ' + (m.file_count || 0) + '</div><div class="sub">至少 1 个在线节点持有</div></div>' +
      '<div class="detail-stat"><div class="k">参与共享节点</div><div class="v">' + (m.online_holders || 0) + ' / ' + (m.total_holders || 0) + '</div><div class="sub">在线 / 总计去重节点</div></div>' +
    '</div>';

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
      return '<div class="tab ' + (s.season === activeSeason ? 'active' : '') + '" onclick="selectMediaSeason(' + s.season + ')">' +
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
            '<strong class="mono">' + esc(epLabel) + '</strong>' +
            multiBadge +
            '<span class="pill ' + (ep.online_files > 0 ? 'ok' : 'muted') + '">在线可用 ' + ep.online_files + '/' + ep.file_count + '</span>' +
          '</div>' +
          '<span class="sub">参与节点 ' + ep.total_holders + ' 个 · 单文件最高在线 ' + ep.max_online_holders + '</span>' +
        '</div>' +
        '<div class="ep-body">' + (ep.files || []).map(renderVersionCard).join('') + '</div>' +
      '</div>';
    }).join('');
    contentHtml =
      '<div class="md-section-hd"><h3>按季 / 集归整（展开可见同集多版本与各文件持有人）</h3></div>' +
      '<div class="tabs">' + seasonTabs + '</div>' +
      epHtml;
  } else {
    const files = d.files || [];
    contentHtml =
      '<div class="md-section-hd"><h3>全部版本（按不同 SHA1 归整，共 ' + files.length + ' 个文件）</h3></div>' +
      '<div class="ver-list">' + (files.map(renderVersionCard).join('') || '<div class="sub">暂无文件</div>') + '</div>';
  }

  body.innerHTML =
    '<div class="md-hero">' +
      '<div class="md-poster">' + posterHtml + '</div>' +
      '<div class="md-info">' +
        '<div class="md-title-row">' +
          '<h2 class="md-title">' + esc(m.title) + (m.year ? (' <span class="sub" style="font-size:15px;font-weight:500">(' + m.year + ')</span>') : '') + '</h2>' +
          '<span class="pill info">' + (isTv ? '剧集' : '电影') + '</span>' +
          ratingBadge +
          '<a href="' + esc(tmdbHref) + '" target="_blank" rel="noopener noreferrer" class="pill muted" style="text-decoration:none">TMDB #' + m.tmdb_id + ' ↗</a>' +
        '</div>' +
        origLine +
        overviewHtml +
      '</div>' +
    '</div>' +
    statsHtml +
    contentHtml;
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
    if (btn) btn.disabled = false;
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
    '<div class="tabs">' +
      '<div class="tab ' + (detailState.tab === 'assisted' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'assisted\')">协助了什么 (' + assistedTotal + ')</div>' +
      '<div class="tab ' + (detailState.tab === 'requested' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'requested\')">请求了什么 (' + requestedTotal + ')</div>' +
      '<div class="tab ' + (detailState.tab === 'resources' ? 'active' : '') + '" onclick="switchNodeDetailTab(\'resources\')">已上传资源 (' + uploadedTotal + ')</div>' +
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

/* ---- Resources Tab Renderer (Poster Wall + File List) ---- */
function renderResourcesPanel() {
  const useListMode = resState.view === 'list' || resState.mediaType === 'unmatched';
  const unmatchedLabel = resState.unmatchedCount > 0 ? ('未识别 (' + resState.unmatchedCount + ')') : '未识别';

  const toolbarHtml =
    '<div class="wall-toolbar">' +
      '<div class="seg">' +
        '<button type="button" class="' + (resState.view === 'wall' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'wall\')">海报墙</button>' +
        '<button type="button" class="' + (resState.view === 'list' && resState.mediaType !== 'unmatched' ? 'active' : '') + '" onclick="setResView(\'list\')">文件表</button>' +
      '</div>' +
      '<div class="seg">' +
        '<button type="button" class="' + (resState.mediaType === 'all' ? 'active' : '') + '" onclick="setResMediaType(\'all\')">全部</button>' +
        '<button type="button" class="' + (resState.mediaType === 'movie' ? 'active' : '') + '" onclick="setResMediaType(\'movie\')">电影</button>' +
        '<button type="button" class="' + (resState.mediaType === 'tv' ? 'active' : '') + '" onclick="setResMediaType(\'tv\')">剧集</button>' +
        '<button type="button" class="' + (resState.mediaType === 'unmatched' ? 'active' : '') + '" onclick="setResMediaType(\'unmatched\')">' + esc(unmatchedLabel) + '</button>' +
      '</div>' +
      '<div class="search-wrap">' +
        '<input id="resSearchInput" value="' + esc(resState.q) + '" placeholder="搜片名 / TMDB ID / SHA1..." onkeydown="if(event.key===\'Enter\')submitResSearch()" />' +
        (resState.q ? '<button type="button" class="ghost sm" onclick="clearResSearch()">清空</button>' : '') +
        '<button type="button" class="primary sm" onclick="submitResSearch()">搜索</button>' +
      '</div>' +
      '<label class="check-line"><input type="checkbox" ' + (resState.onlineOnly ? 'checked' : '') + ' onchange="setResOnlineOnly(this.checked)" /> 仅看在线</label>' +
      (!useListMode ? (
        '<select onchange="setResSort(this.value)" title="排序方式">' +
          '<option value="updated"' + (resState.sort === 'updated' ? ' selected' : '') + '>最新入池</option>' +
          '<option value="holders"' + (resState.sort === 'holders' ? ' selected' : '') + '>持有最多</option>' +
          '<option value="files"' + (resState.sort === 'files' ? ' selected' : '') + '>文件最多</option>' +
          '<option value="size"' + (resState.sort === 'size' ? ' selected' : '') + '>体积最大</option>' +
          '<option value="year"' + (resState.sort === 'year' ? ' selected' : '') + '>上映年份</option>' +
          '<option value="rating"' + (resState.sort === 'rating' ? ' selected' : '') + '>TMDB 评分</option>' +
        '</select>'
      ) : '') +
    '</div>';

  let bannerHtml = '';
  if (!useListMode && !resState.loading && !resState.error) {
    if (!resState.tmdbConfigured) {
      bannerHtml = '<div class="wall-banner warn">' +
        '<span>尚未配置 TMDB API Key，当前以默认封面展示。配置后将自动拉取并本地缓存作品海报、评分与简介。</span>' +
        '<button type="button" class="sm primary" onclick="openTmdbModal()">配置 TMDB</button>' +
      '</div>';
    } else if (resState.pendingMetadata > 0) {
      bannerHtml = '<div class="wall-banner">' +
        '<span>正在后台拉取本页 ' + resState.pendingMetadata + ' 部作品的 TMDB 海报元数据，稍后自动刷新显示...</span>' +
        '<button type="button" class="sm" onclick="loadResourcesTab()">立即刷新</button>' +
      '</div>';
    }
  }

  if (resState.error) {
    return toolbarHtml + '<div class="msg show err">' + esc(resState.error) + '</div>';
  }
  if (resState.loading) {
    return toolbarHtml + '<div class="empty-box">正在加载资源数据...</div>';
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
    return toolbarHtml +
      '<div class="table-wrap"><table><thead><tr><th>资源名</th><th>TMDB / 集数</th><th>规格 / 大小</th><th>在线 / 总持有人</th><th>SHA1</th></tr></thead><tbody>' +
      (rows || '<tr><td colspan="5" class="sub">' + (resState.mediaType === 'unmatched' ? '没有未识别 TMDB 的文件' : '暂无符合条件的资源') + '</td></tr>') +
      '</tbody></table></div>' + pager;
  }

  const items = resState.wallItems || [];
  const total = resState.wallTotal || 0;
  const totalPages = Math.max(1, Math.ceil(total / resState.pageSize));
  if (!items.length) {
    const emptyHint = resState.unmatchedCount > 0 && !resState.q && resState.mediaType === 'all'
      ? '当前没有带 TMDB ID 的影视资源，可点击上方「' + esc(unmatchedLabel) + '」查看未识别文件。'
      : '暂无符合条件的影视作品';
    return toolbarHtml + bannerHtml + '<div class="empty-box">' + emptyHint + '</div>';
  }

  const cardsHtml = items.map(item => {
    const isTv = item.media_type === 'tv';
    const posterUrl = buildPosterUrl(resState.posterBaseUrl, item.poster_path);
    const imgHtml = posterUrl
      ? ('<img src="' + esc(posterUrl) + '" alt="' + esc(item.title) + '" loading="lazy" decoding="async" onerror="this.style.display=\'none\';this.nextElementSibling.style.display=\'flex\'" /><div style="display:none;position:absolute;inset:0">' + renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id) + '</div>')
      : renderPosterFallbackHTML(item.media_type, item.title, item.tmdb_id);
    const rightBadge = isTv
      ? (item.episode_count > 0 ? (item.episode_count + ' 集') : (item.file_count + ' 文件'))
      : (item.file_count + ' 版本');
    const qTags = (item.qualities || []).slice(0, 2).map(q => '<span class="poster-chip">' + esc(q) + '</span>').join('');
    const onlineChip = item.online_holders > 0
      ? ('<span class="poster-chip online">在线 ' + item.online_holders + '</span>')
      : '<span class="poster-chip offline">离线</span>';
    const ratingHtml = item.vote_average > 0 ? ('<span class="poster-rating">★ ' + Number(item.vote_average).toFixed(1) + '</span>') : '';
    const metaLeft = (item.year ? (item.year + ' · ') : '') + fmtBytes(item.total_size || 0);
    const metaRight = isTv && item.file_count > item.episode_count ? (item.file_count + ' 文件') : ('共 ' + (item.total_holders || 0) + ' 人');

    return '<article class="poster-card" onclick="openMediaDetail(\'' + esc(item.media_type) + '\',' + Number(item.tmdb_id) + ')">' +
      '<div class="poster-box">' +
        imgHtml +
        '<span class="poster-top-left"><span class="dot ' + (item.online_files > 0 ? 'on' : '') + '" style="margin-right:0;width:6px;height:6px"></span>' + (isTv ? '剧集' : '电影') + '</span>' +
        '<span class="poster-top-right">' + esc(rightBadge) + '</span>' +
        '<div class="poster-scrim">' +
          '<div class="poster-tags">' + qTags + onlineChip + '</div>' +
          ratingHtml +
        '</div>' +
      '</div>' +
      '<div class="poster-cap">' +
        '<div class="poster-title" title="' + esc(item.title) + '">' + esc(item.title) + '</div>' +
        '<div class="poster-meta"><span>' + esc(metaLeft) + '</span><span>' + esc(metaRight) + '</span></div>' +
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

  return toolbarHtml + bannerHtml + '<div class="poster-grid">' + cardsHtml + '</div>' + pagerHtml;
}

function render() {
  const panel = document.getElementById('panel');
  if (currentTab === 'nodes') {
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
        '<button onclick="openNodeDetail(\'' + esc(n.node_id) + '\',\'assisted\')">详情</button>' +
        (n.status === 'pending' ? '<button class="good" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'approve\')">批准接入</button><button class="danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'reject\')">拒绝</button><button class="danger" onclick="deleteNode(\'' + esc(n.node_id) + '\')">删除</button>' : '') +
        (n.status === 'approved' ? '<button class="danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'revoke\')">吊销</button>' : '') +
        ((n.status === 'revoked' || n.status === 'rejected') ? '<button class="primary" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'enable\')">重新启用</button><button class="danger" onclick="deleteNode(\'' + esc(n.node_id) + '\')">删除</button>' : '') +
      '</td></tr>';
    }).join('');
    panel.innerHTML = '<div class="panel-bar">' +
      '<div class="sub">自动在线检测：<strong>' + esc(intervalText) + '</strong> · 上次检测：' + esc(lastCheckText) + ' · 点击节点名称可查看协助/请求明细</div>' +
      '<button id="checkNodesBtn" onclick="checkNodesNow()">立即检测在线</button>' +
      '</div>' +
      '<table><thead><tr><th>节点名称 / ID</th><th>状态</th><th>最近在线</th><th>已上传资源</th><th>申请备注</th><th>协助 / 请求</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="7" class="sub">暂无节点</td></tr>') + '</tbody></table>';
  } else if (currentTab === 'invites') {
    const rows = cache.invites.map(inv => '<tr>' +
      '<td class="mono">' + esc(inv.code) + '</td>' +
      '<td>' + esc(inv.note || '-') + '</td>' +
      '<td>' + inv.used_count + ' / ' + inv.max_uses + '</td>' +
      '<td><span class="pill ' + (inv.revoked ? 'revoked' : 'approved') + '">' + (inv.revoked ? '已吊销' : '有效') + '</span></td>' +
      '<td>' + (!inv.revoked ? '<button class="danger" onclick="revokeInvite(\'' + esc(inv.code) + '\')">吊销</button>' : '-') + '</td></tr>').join('');
    panel.innerHTML = '<div style="display:flex;gap:8px;margin-bottom:14px;flex-wrap:wrap">' +
      '<input id="invNote" placeholder="备注（如：发给朋友A）" style="width:240px" />' +
      '<input id="invUses" type="number" value="1" min="1" max="50" style="width:90px" />' +
      '<button class="primary" onclick="createInvite()">生成邀请码</button></div>' +
      '<table><thead><tr><th>邀请码</th><th>备注</th><th>使用次数</th><th>状态</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无邀请码</td></tr>') + '</tbody></table>';
  } else if (currentTab === 'resources') {
    panel.innerHTML = renderResourcesPanel();
  } else {
    const rows = cache.audits.map(a => '<tr>' +
      '<td title="' + esc(fmtDateTime(a.created_at)) + '"><div>' + esc(fmtRelativeTime(a.created_at)) + '</div><div class="sub mono">' + esc(a.request_id) + '</div></td>' +
      '<td>' + renderPeerNode(a.requester_node_id, a.requester_node_name) + '<div class="sub">↓ 请求协助</div>' + renderPeerNode(a.holder_node_id, a.holder_node_name) + '</td>' +
      '<td>' + renderAuditResource(a) + '</td>' +
      '<td><span class="pill ' + esc(a.status) + '">' + esc(a.status) + (a.error_code ? (' · ' + esc(a.error_code)) : '') + '</span></td>' +
      '<td class="mono">' + (a.latency_ms || 0) + ' ms</td></tr>').join('');
    panel.innerHTML = '<table><thead><tr><th>时间 / Request ID</th><th>请求 → 协助节点</th><th>资源</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无审计记录</td></tr>') + '</tbody></table>';
  }
}
refreshAll();
</script>
</body>
</html>`
