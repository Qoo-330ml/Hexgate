package hexpoolserver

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
  .token-bar { display: flex; gap: 8px; align-items: center; }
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
  .tabs { display: flex; gap: 8px; margin-bottom: 14px; }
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
</style>
</head>
<body>
<div class="wrap">
  <header>
    <h1>HexPool 私密网关 <span class="badge">审批制 · 零 Cookie 中转</span></h1>
    <div class="token-bar">
      <input id="adminToken" type="password" placeholder="输入 Admin Token" style="width:220px" />
      <button class="primary" onclick="saveTokenAndLoad()">连接</button>
      <button onclick="refreshAll()">刷新</button>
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
  <div id="panel" class="card">请输入管理员 Token 并点击「连接」。</div>
</div>
<script>
let currentTab = 'nodes';
let cache = { overview: null, nodes: [], invites: [], resources: [], audits: [] };

function getToken() { return localStorage.getItem('hexpool_admin_token') || ''; }
function showMsg(text, ok) {
  const el = document.getElementById('msg');
  el.textContent = text;
  el.className = 'msg show ' + (ok ? 'ok' : 'err');
}
async function api(path, opts = {}) {
  const token = getToken();
  const res = await fetch(path, {
    ...opts,
    headers: { 'Content-Type': 'application/json', 'X-Admin-Token': token, ...(opts.headers || {}) },
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}
function saveTokenAndLoad() {
  const v = document.getElementById('adminToken').value.trim();
  localStorage.setItem('hexpool_admin_token', v);
  refreshAll();
}
function switchTab(t) {
  currentTab = t;
  document.querySelectorAll('.tab').forEach(el => el.classList.toggle('active', el.dataset.tab === t));
  render();
}
async function refreshAll() {
  if (!getToken()) return;
  try {
    const [ov, nodes, invites, resources, audits] = await Promise.all([
      api('/hexpool/admin/api/overview'),
      api('/hexpool/admin/api/nodes'),
      api('/hexpool/admin/api/invites'),
      api('/hexpool/admin/api/resources?page_size=50'),
      api('/hexpool/admin/api/audits?limit=50'),
    ]);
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
function esc(s) { return String(s ?? '').replace(/[&<>"']/g, m => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[m])); }
function fmtBytes(n) {
  if (!n) return '0 B';
  const u = ['B','KB','MB','GB','TB']; let i = 0; let v = Number(n);
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return v.toFixed(i ? 2 : 0) + ' ' + u[i];
}
function render() {
  const panel = document.getElementById('panel');
  if (currentTab === 'nodes') {
    const rows = cache.nodes.map(n => '<tr>' +
      '<td><span class="dot ' + (n.online ? 'on' : '') + '"></span><strong>' + esc(n.node_name) + '</strong><div class="sub mono">' + esc(n.node_id) + '</div></td>' +
      '<td><span class="pill ' + esc(n.status) + '">' + esc(n.status) + '</span></td>' +
      '<td>' + esc(n.note || '-') + '</td>' +
      '<td>' + (n.assist_success_count || 0) + ' / ' + (n.assist_fail_count || 0) + '</td>' +
      '<td class="row-actions">' +
        (n.status === 'pending' ? '<button class="good" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'approve\')">批准接入</button><button class="danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'reject\')">拒绝</button>' : '') +
        (n.status === 'approved' ? '<button class="danger" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'revoke\')">吊销</button>' : '') +
        ((n.status === 'revoked' || n.status === 'rejected') ? '<button class="primary" onclick="nodeAction(\'' + esc(n.node_id) + '\',\'enable\')">重新启用</button>' : '') +
      '</td></tr>').join('');
    panel.innerHTML = '<table><thead><tr><th>节点名称 / ID</th><th>状态</th><th>申请备注</th><th>协助成功/失败</th><th>操作</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无节点</td></tr>') + '</tbody></table>';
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
      '<td>' + (r.online_holders_count || 0) + ' / ' + (r.total_holders_count || 0) + (r.has_ed2k ? ' · ed2k' : '') + '</td>' +
      '<td class="mono">' + esc(r.sha1).slice(0,12) + '…</td></tr>').join('');
    panel.innerHTML = '<table><thead><tr><th>资源名</th><th>TMDB / 集数</th><th>大小</th><th>在线/总持有人</th><th>SHA1</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无共享资源</td></tr>') + '</tbody></table>';
  } else {
    const rows = cache.audits.map(a => '<tr>' +
      '<td class="mono">' + esc(a.request_id) + '</td>' +
      '<td class="mono">' + esc(a.requester_node_id) + ' → ' + esc(a.holder_node_id || '-') + '</td>' +
      '<td class="mono">' + esc(a.sha1).slice(0,12) + '…</td>' +
      '<td><span class="pill ' + esc(a.status) + '">' + esc(a.status) + (a.error_code ? (' · ' + esc(a.error_code)) : '') + '</span></td>' +
      '<td>' + (a.latency_ms || 0) + ' ms</td></tr>').join('');
    panel.innerHTML = '<table><thead><tr><th>Request ID</th><th>请求 → 协助节点</th><th>SHA1</th><th>结果</th><th>耗时</th></tr></thead><tbody>' + (rows || '<tr><td colspan="5" class="sub">暂无审计记录</td></tr>') + '</tbody></table>';
  }
}
document.getElementById('adminToken').value = getToken();
if (getToken()) refreshAll();
</script>
</body>
</html>`
