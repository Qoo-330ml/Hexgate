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
    --bg: #0b0e14; --panel: #131822; --panel-2: #192130; --border: #263145;
    --text: #e6edf7; --muted: #8b9bb4; --accent: #38bdf8; --good: #22c55e; --warn: #f59e0b; --bad: #ef4444;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: var(--bg); color: var(--text); }
  .wrap { max-width: 1120px; margin: 0 auto; padding: 24px 20px 64px; }
  header { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 20px; border-bottom: 1px solid var(--border); padding-bottom: 16px; }
  h1 { margin: 0; font-size: 20px; font-weight: 600; display: flex; align-items: center; gap: 8px; }
  .badge { font-size: 11px; padding: 2px 8px; border-radius: 999px; background: rgba(56,189,248,.14); color: var(--accent); border: 1px solid rgba(56,189,248,.35); }
  .toolbar { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
  .user-tag { font-size: 12px; color: var(--muted); padding: 6px 10px; border-radius: 6px; background: var(--panel); border: 1px solid var(--border); }
  input, button { font-size: 13px; border-radius: 6px; border: 1px solid var(--border); background: var(--panel-2); color: var(--text); padding: 7px 10px; }
  button { cursor: pointer; font-weight: 500; }
  button.primary { background: #0284c7; border-color: #0ea5e9; color: #fff; }
  button.good { background: #15803d; border-color: #22c55e; color: #fff; }
  button.danger { background: #991b1b; border-color: #ef4444; color: #fff; }
  button:disabled { opacity: .5; cursor: not-allowed; }
  .stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(170px, 1fr)); gap: 12px; margin-bottom: 20px; }
  .stat { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 14px; }
  .stat .k { color: var(--muted); font-size: 12px; }
  .stat .v { font-size: 24px; font-weight: 700; margin-top: 6px; }
  .tabs { display: flex; gap: 8px; margin-bottom: 14px; flex-wrap: wrap; }
  .tab { background: var(--panel); border: 1px solid var(--border); padding: 8px 14px; border-radius: 8px; color: var(--muted); cursor: pointer; }
  .tab.active { background: var(--panel-2); color: var(--text); border-color: var(--accent); }
  .card { background: var(--panel); border: 1px solid var(--border); border-radius: 10px; padding: 16px; overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { text-align: left; padding: 10px 8px; border-bottom: 1px solid var(--border); vertical-align: middle; }
  th { color: var(--muted); font-weight: 500; }
  .pill { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 11px; }
  .pill.approved, .pill.ok { background: rgba(34,197,94,.16); color: #4ade80; }
  .pill.pending { background: rgba(245,158,11,.16); color: #fbbf24; }
  .pill.rejected, .pill.revoked, .pill.failed { background: rgba(239,68,68,.16); color: #f87171; }
  .dot { display: inline-block; width: 8px; height: 8px; border-radius: 50%; margin-right: 6px; background: #64748b; }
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
  .modal-bg { position: fixed; inset: 0; background: rgba(0,0,0,.6); display: none; align-items: center; justify-content: center; padding: 16px; z-index: 100; }
  .modal-bg.show { display: flex; }
  .modal { width: 100%; max-width: 380px; background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 20px; }
  .modal.modal-lg { max-width: 920px; max-height: 86vh; display: flex; flex-direction: column; padding: 0; overflow: hidden; }
  .modal-hd { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 16px 20px; border-bottom: 1px solid var(--border); flex-wrap: wrap; }
  .modal-hd-title { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
  .modal-hd h2 { margin: 0; font-size: 16px; }
  .modal-body { padding: 16px 20px 20px; overflow-y: auto; flex: 1; }
  .detail-stats { display: grid; grid-template-columns: repeat(auto-fit, minmax(160px, 1fr)); gap: 10px; margin-bottom: 16px; }
  .detail-stat { background: var(--panel-2); border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; }
  .detail-stat .k { color: var(--muted); font-size: 11px; }
  .detail-stat .v { font-size: 16px; font-weight: 600; margin-top: 4px; }
  .link-btn { background: none; border: none; padding: 0; color: var(--text); font: inherit; text-align: left; cursor: pointer; display: inline-flex; align-items: center; }
  .link-btn:hover { color: var(--accent); text-decoration: underline; }
  .table-wrap { overflow-x: auto; }
  .modal h2 { margin: 0 0 12px; font-size: 16px; }
  .modal input { width: 100%; margin-bottom: 10px; }
  .modal-actions { display: flex; gap: 8px; justify-content: flex-end; margin-top: 8px; }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <h1>HexPool 私密网关 <span class="badge">审批制 · 零 Cookie 中转</span></h1>
    <div class="toolbar">
      <span class="user-tag" id="userTag">管理员</span>
      <button class="primary" onclick="refreshAll()">刷新</button>
      <button onclick="openPwdModal()">修改密码</button>
      <button class="danger" onclick="logout()">退出登录</button>
    </div>
  </header>
  <div id="msg" class="msg"></div>
  <div class="stats" id="stats">
    <div class="stat"><div class="k">待审批节点</div><div class="v" id="sPending">-</div></div>
    <div class="stat"><div class="k">已批准 / 在线节点</div><div class="v" id="sNodes">-</div></div>
    <div class="stat"><div class="k">共享资源总数</div><div class="v" id="sRes">-</div></div>
    <div class="stat"><div class="k">持有人副本记录</div><div class="v" id="sHolders">-</div></div>
  </div>
  <div class="tabs">
    <div class="tab active" data-tab="nodes" onclick="switchTab('nodes')">节点审批与管理</div>
    <div class="tab" data-tab="invites" onclick="switchTab('invites')">一次性邀请码</div>
    <div class="tab" data-tab="resources" onclick="switchTab('resources')">资源索引</div>
    <div class="tab" data-tab="audits" onclick="switchTab('audits')">算签中转审计</div>
  </div>
  <div id="panel" class="card">正在加载网关数据...</div>
</div>
<div class="modal-bg" id="pwdModal">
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
let cache = { overview: null, nodes: [], invites: [], resources: [], audits: [] };
let detailState = { nodeId: '', tab: 'assisted', data: null, loading: false, error: '' };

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
  render();
}
async function refreshAll() {
  try {
    const [me, ov, nodes, invites, resources, audits] = await Promise.all([
      api('/hexpool/admin/api/me'),
      api('/hexpool/admin/api/overview'),
      api('/hexpool/admin/api/nodes'),
      api('/hexpool/admin/api/invites'),
      api('/hexpool/admin/api/resources?page_size=50'),
      api('/hexpool/admin/api/audits?limit=50'),
    ]);
    document.getElementById('userTag').textContent = '当前登录: ' + (me.username || 'admin');
    cache = { overview: ov, nodes: nodes.items || [], invites: invites.items || [], resources: resources.items || [], audits: audits.items || [] };
    document.getElementById('sPending').textContent = ov.pending_nodes ?? 0;
    document.getElementById('sNodes').textContent = (ov.approved_nodes ?? 0) + ' / ' + (ov.online_nodes ?? 0);
    document.getElementById('sRes').textContent = ov.total_resources ?? 0;
    document.getElementById('sHolders').textContent = ov.total_holders ?? 0;
    showMsg('网关数据已同步', true);
    render();
  } catch (e) {
    showMsg('加载失败: ' + e.message, false);
  }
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
  if (ev.key === 'Escape' && detailState.nodeId) closeNodeDetail();
});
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
    const rows = cache.resources.map(r => '<tr>' +
      '<td><strong>' + esc(r.tmdb_title || r.file_name) + '</strong><div class="sub mono">' + esc(r.file_name) + '</div></td>' +
      '<td>' + (r.tmdb_id ? ('TMDB ' + r.tmdb_id + (r.season ? (' S' + String(r.season).padStart(2,'0') + 'E' + String(r.episode).padStart(2,'0')) : '')) : '-') + '</td>' +
      '<td>' + fmtBytes(r.file_size) + '</td>' +
      '<td>' + (r.online_holders_count || 0) + ' / ' + (r.total_holders_count || 0) + '</td>' +
      '<td class="mono">' + esc(r.sha1).slice(0,12) + '…</td></tr>').join('');
    panel.innerHTML = '<table><thead><tr><th>资源名</th><th>TMDB / 集数</th><th>大小</th><th>在线/总持有人</th><th>SHA1</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无共享资源</td></tr>') + '</tbody></table>';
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
