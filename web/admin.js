let sourceList = [];
let sourcesLoaded = false;
let sourceActionPending = false;
let sourceCheckPending = false;
let sourceCheckTimer;
let settingsPending = false;
let logsLoading = false;

const adminDate = new Intl.DateTimeFormat('zh-CN', {year:'numeric', month:'2-digit', day:'2-digit'});
const adminTime = new Intl.DateTimeFormat('zh-CN', {hour:'2-digit', minute:'2-digit', second:'2-digit', hour12:false});
const sourceManual = () => settings.sort_mode === 'manual';

function toggleSourceImport(open = $('source-import').hidden) {
  $('source-import').hidden = !open;
  const toggle = $('source-import-open');
  toggle.setAttribute('aria-expanded', open);
  toggle.textContent = open ? '收起导入' : '导入音源';
  if(open) $('src-url').focus();
}

function sourceStatus(message, error = false) {
  const status = $('source-status');
  status.hidden = !message;
  status.textContent = message;
  status.classList.toggle('is-error', error);
}

function sourceAvailable(source) {
  return source.enabled && Boolean(source.platforms?.length);
}

async function loadSources() {
  if(!sourcesLoaded) $('source-list').innerHTML = '<p class="empty">正在加载音源…</p>';
  try {
    sourceList = await api('/api/sources');
    sourcesLoaded = true;
    renderSources();
  } catch(error) {
    if(!sourcesLoaded) $('source-list').innerHTML = '<p class="empty">音源列表暂时不可用</p>';
    sourceStatus(error.message, true);
  }
}

function renderSources(focusId = '') {
  const manual = sourceManual();
  const usable = sourceList.filter(sourceAvailable).length;
  $('source-count').textContent = sourcesLoaded ? `${sourceList.length} 个音源 · ${usable} 个可参与解析` : '';
  $('source-sort-mode').value = manual ? 'manual' : 'auto';
  $('source-sort-mode').disabled = settingsPending || sourceActionPending;
  $('source-sort-note').textContent = manual
    ? '同平台按列表顺序探测。可上下移动，或在更多操作中指定位置。'
    : '同平台按健康分从高到低安排探测，同分沿用手动顺序。';
  const all = $('source-test-all');
  all.disabled = sourceCheckPending || !sourceList.some(source => source.enabled);
  all.textContent = sourceCheckPending ? '测速中…' : '全部测速';
  if(!sourcesLoaded) return;
  if(!sourceList.length) {
    $('source-list').innerHTML = '<p class="empty">暂无音源</p>';
    return;
  }

  // Use the saved order as the stable tie-breaker, just like orderedSources.
  const rows = manual ? sourceList : [...sourceList].sort((a,b) =>
    Number(sourceAvailable(b)) - Number(sourceAvailable(a)) || b.health - a.health);
  $('source-list').innerHTML = `<div class="admin-list source-results">
    <div class="source-columns admin-columns" aria-hidden="true"><span>音源</span><span>健康度</span><span>解析统计</span><span>操作</span></div>
    <ol class="admin-list-rows" aria-label="音源列表">${rows.map((source,index) => sourceRow(source,index,manual)).join('')}</ol>
  </div>`;
  if(focusId) $(focusId)?.focus({preventScroll:true});
}

function sourceRow(s, index, manual) {
  const health = Math.max(0,Math.min(100,s.health));
  const grade = health >= 70 ? 'good' : health >= 40 ? 'mid' : 'bad';
  const platforms = (s.platforms || []).map(platform => `<span class="badge">${esc(PLATFORM[platform] || platform)}</span>`).join('');
  const badge = !s.enabled ? '<span class="badge">已停用</span>' :
    platforms ? '<span class="badge good">已启用</span>' : '<span class="badge mid">平台不兼容</span>';
  const lastCheck = s.last_check ? new Date(s.last_check * 1000).toLocaleString() : '未测速';
  const busy = sourceActionPending ? 'disabled' : '';
  return `<li class="source-row source-columns">
    <div class="source-identity">
      ${manual ? `<span class="source-position" aria-label="位置 ${index+1}">${index+1}</span>` : ''}
      <div class="source-names"><strong title="${esc(s.name)}">${esc(s.name)}</strong>
      <div class="source-badges">${badge}${platforms}${s.subscribe ? '<span class="badge">订阅更新</span>' : ''}</div></div>
    </div>
    <div class="source-health"><span class="admin-caption">健康度</span><span class="source-score ${grade}">${Math.round(health)}</span></div>
    <dl class="source-metrics"><div><dt>成功</dt><dd>${s.ok_count}</dd></div><div><dt>失败</dt><dd>${s.fail_count}</dd></div><div><dt>平均</dt><dd>${s.avg_ms ? `${s.avg_ms} ms` : '—'}</dd></div></dl>
    <div class="source-controls">
      <div class="source-primary-actions">
        <button class="btn ghost small" id="source-check-${s.id}" ${busy} onclick="sourceAction(this,${s.id},'check')">测速</button>
        <button class="btn ghost small" id="source-toggle-${s.id}" ${busy} onclick="sourceAction(this,${s.id},'toggle')">${s.enabled ? '停用' : '启用'}</button>
        ${manual ? `<div class="source-move-buttons" role="group" aria-label="调整音源位置">
          <button class="btn ghost small" id="source-up-${s.id}" aria-label="上移 ${esc(s.name)}" title="上移" ${index === 0 || busy ? 'disabled' : ''} onclick="sourceAction(this,${s.id},'move',{dir:-1})">↑</button>
          <button class="btn ghost small" id="source-down-${s.id}" aria-label="下移 ${esc(s.name)}" title="下移" ${index === sourceList.length-1 || busy ? 'disabled' : ''} onclick="sourceAction(this,${s.id},'move',{dir:1})">↓</button>
        </div>` : ''}
      </div>
      <details class="source-more" ontoggle="revealSourceDetails(this)"><summary class="btn ghost small" id="source-more-${s.id}" aria-label="${esc(s.name)}的更多操作">更多</summary>
      <div class="source-detail">
        ${manual ? `<form class="source-position-form" onsubmit="event.preventDefault();moveSourceTo(this,${s.id})">
          <label for="source-position-${s.id}">移至第</label><input id="source-position-${s.id}" type="number" min="1" max="${sourceList.length}" value="${index+1}" required>
          <span>位</span><button class="btn ghost small" type="submit" ${busy}>移动</button></form>` : ''}
        <div class="source-detail-data"><span>上次测速</span><span>${esc(lastCheck)}</span></div>
        ${s.last_error ? `<p class="source-error">${esc(s.last_error)}</p>` : ''}
        <button class="btn danger small" ${busy} onclick="sourceAction(this,${s.id},'delete')">删除音源</button>
      </div></details>
    </div>
  </li>`;
}

function revealSourceDetails(details) {
  if(!details.open) return;
  document.querySelectorAll('.source-more[open]').forEach(item => {if(item !== details) item.open = false});
  details.querySelector('.source-detail').scrollIntoView({block:'nearest',inline:'nearest'});
}

function moveSourceTo(form, id) {
  const position = form.querySelector('input').valueAsNumber;
  sourceAction(form.querySelector('button'), id, 'move', {position});
}

async function sourceAction(button, id, action, body = {}) {
  if(sourceActionPending) return;
  const source = sourceList.find(item => item.id === id);
  if(!source) return;
  if(action === 'delete' && !await confirmAction(`删除音源「${source.name}」？`)) return;
  const restoreFocus = button.id || `source-more-${id}`;
  const pending = {check:'测速中…',toggle:'更新状态…',move:'保存顺序…',delete:'删除中…'};
  const done = {check:'测速结束',toggle:source.enabled ? '音源已停用' : '音源已启用',move:'顺序已保存',delete:'音源已删除'};
  sourceActionPending = true;
  $('source-sort-mode').disabled = true;
  button.disabled = true;
  button.setAttribute('aria-busy','true');
  sourceStatus(`${source.name} · ${pending[action]}`);
  try {
    sourceList = await api(`/api/sources/${id}/${action}`, {method:'POST',body:JSON.stringify(body)});
    const checked = sourceList.find(item => item.id === id);
    let outcome = done[action];
    if(action === 'check') {
      if(checked?.last_error) outcome = checked.last_error;
      else if(!checked?.last_check) outcome = '暂无可用于测速的曲目';
    }
    sourceStatus(`${source.name} · ${outcome}`, action === 'check' && Boolean(checked?.last_error));
  } catch(error) {
    sourceStatus(error.message,true);
  } finally {
    sourceActionPending = false;
    renderSources(restoreFocus);
  }
}

async function importSourceURL(form) {
  const payload = {url:$('src-url').value.trim(), subscribe:$('src-sub').checked};
  await importSources(form, [payload], item => item);
}

async function importSourceFile(form) {
  const input = $('src-file');
  const files = Array.from(input.files);
  if(!files.length || sourceActionPending) return;
  input.disabled = true;
  try {
    await importSources(form, files, async file => ({name:file.name.replace(/\.js$/i,''), script:await file.text()}));
  } finally {
    input.disabled = false;
  }
}

async function importSources(form, items, prepare) {
  const button = form.querySelector('button[type="submit"]');
  if(sourceActionPending || button.disabled) return;
  sourceActionPending = true;
  $('source-sort-mode').disabled = true;
  const label = button.textContent;
  button.disabled = true;
  const errors = $('source-import-errors');
  errors.hidden = true;
  errors.replaceChildren();
  const imported = [];
  const failed = [];
  try {
    for(const [index,item] of items.entries()) {
      button.textContent = items.length === 1 ? '导入中…' : `导入中 ${index+1}/${items.length}`;
      try {
        const body = JSON.stringify(await prepare(item));
        const source = await api('/api/sources/import', {method:'POST',body});
        imported.push(source);
      } catch(error) {
        failed.push(item.name ? `${item.name}：${error.message}` : error.message);
      }
    }
    if(imported.length) {
      form.reset();
      await loadSources();
    }
    if(!failed.length) {
      toggleSourceImport(false);
      $('source-import-open').focus();
      sourceStatus(items.length === 1 ? `已导入「${imported[0].name}」` : `已导入 ${imported.length} 个音源`);
    } else if(items.length === 1) {
      sourceStatus(failed[0],true);
    } else {
      sourceStatus(`导入完成：${imported.length} 个成功，${failed.length} 个失败`,true);
      for(const message of failed) {
        const entry = document.createElement('li');
        entry.textContent = message;
        errors.append(entry);
      }
      errors.hidden = false;
    }
  } finally {
    button.disabled = false;
    button.textContent = label;
    sourceActionPending = false;
    renderSources();
  }
}

function setCheckState(running) {
  sourceCheckPending = running;
  const button = $('source-test-all');
  button.disabled = running || !sourceList.some(source => source.enabled);
  button.textContent = running ? '测速中…' : '全部测速';
}

async function checkAllSources() {
  if(sourceCheckPending) return;
  setCheckState(true);
  sourceStatus('正在检测已启用的音源…');
  try {
    await api('/api/sources/check-all',{method:'POST',body:'{}'});
    await watchSourceChecks();
  } catch(error) {
    setCheckState(false);
    sourceStatus(error.message,true);
  }
}

async function watchSourceChecks() {
  clearTimeout(sourceCheckTimer);
  try {
    const {running} = await api('/api/sources/check-all');
    if(running) {
      sourceCheckTimer = setTimeout(watchSourceChecks,2000);
      return;
    }
    setCheckState(false);
    sourceStatus('全部测速结束');
    if(!sourceActionPending) await loadSources();
  } catch(error) {
    setCheckState(false);
    sourceStatus(`无法读取测速状态：${error.message}`,true);
  }
}

const SETTING_GROUPS = [
  ['播放',[
    ['quality','默认音质',[['128k','128k'],['320k','320k'],['flac','FLAC'],['flac24bit','Hi-Res']]],
    ['proxy','网页同源播放'], ['preload','播放预加载']
  ]],
  ['解析',[
    ['resolve_mode','解析方式',[['concurrent','并发探测'],['serial','串行探测']]],
    ['concurrency','并发音源数','number'], ['source_timeout','单音源超时（秒）','number'],
    ['health_interval_min','健康检测间隔（分钟）','number'],
    ['sort_mode','解析优先级',[['auto','自动排序'],['manual','手动排序']]]
  ]],
  ['WebDAV',[
    ['dav_redirect','直链重定向'], ['dav_write','允许写入本地目录'], ['dav_sidecars','封面与歌词文件']
  ]],
  ['访问控制',[
    ['lan_only','仅允许局域网访问'], ['trust_proxy','信任反代 X-Forwarded-For']
  ]]
];

function renderSettings() {
  $('settings-form').innerHTML = SETTING_GROUPS.map(([name,fields]) =>
    `<section class="panel settings-group"><h3>${name}</h3>${fields.map(([key,label,options]) => {
      const id = `setting-${key}`;
      const onchange = `setSetting('${key}',this.value)`;
      let control;
      if(Array.isArray(options)) {
        control = `<select id="${id}" onchange="${onchange}">${options.map(([value,text]) =>
          `<option value="${value}" ${settings[key] === value ? 'selected' : ''}>${text}</option>`).join('')}</select>`;
      } else if(options === 'number') {
        control = `<input id="${id}" type="number" step="1" value="${esc(settings[key] || '')}" onchange="${onchange}">`;
      } else {
        const on = settings[key] === '1';
        control = `<button id="${id}" class="switch ${on ? 'on' : ''}" role="switch" aria-label="${label}" aria-checked="${on}" onclick="setSetting('${key}','${on ? '0' : '1'}')"></button>`;
      }
      return `<div class="setting-row"><label for="${id}">${label}</label>${control}</div>`;
    }).join('')}</section>`).join('');
  document.querySelectorAll('#settings-form :is(button,input,select)').forEach(el => {el.disabled = settingsPending});
  if(sourcesLoaded) renderSources();
  else $('source-sort-mode').value = sourceManual() ? 'manual' : 'auto';
}

async function setSetting(key, value) {
  if(settingsPending) return;
  const focusId = document.activeElement.id;
  const status = $('settings-status');
  settingsPending = true;
  $('source-sort-mode').disabled = true;
  document.querySelectorAll('#settings-form :is(button,input,select)').forEach(el => {el.disabled = true});
  status.textContent = '保存中…';
  status.classList.remove('is-error');
  if(focusId === 'source-sort-mode') sourceStatus('正在保存解析优先级…');
  try {
    const data = await api('/api/settings',{method:'POST',body:JSON.stringify({[key]:value})});
    settings = data.settings;
    status.textContent = '已保存';
    if(focusId === 'source-sort-mode') sourceStatus('解析优先级已保存');
  } catch(error) {
    status.textContent = error.message;
    status.classList.add('is-error');
    if(focusId === 'source-sort-mode') sourceStatus(error.message,true);
  } finally {
    settingsPending = false;
    $('source-sort-mode').disabled = sourceActionPending;
    renderSettings();
    if(focusId) $(focusId)?.focus({preventScroll:true});
  }
}

const ROLE_LABELS = {admin:'管理员',write:'读写',read:'只读'};
let mountConfigs = [];
let mountProtocol;
let mountBusy = false;
const mountDialog = document.getElementById('mount-dialog');

function renderMounts(mounts = []) {
  mountConfigs = mounts;
  const webdav = `<div class="mount-row"><dt>WebDAV</dt><dd class="mount-heading"><span class="badge good">已启用</span></dd>
    <dd class="mount-details"><span class="mount-address">${esc(location.origin)}/dav/</span><p class="small muted mount-note">使用 TuneDav 登录账号。</p></dd></div>`;
  $('mount-list').innerHTML = webdav + mounts.map(mount => {
    const enabled = mount.enabled;
    const status = enabled ? '已启用' : mount.error ? '启动失败' : '未启用';
    return `<div class="mount-row"><dt>${esc(mount.name)}</dt><dd class="mount-heading">
      <span class="badge ${enabled ? 'good' : mount.error ? 'bad' : ''}">${status}</span>
      ${isAdmin() ? `<button type="button" class="btn ${enabled ? 'ghost' : ''} small" data-mount-protocol="${esc(mount.protocol)}" onclick="toggleMount(this)" aria-label="${enabled ? '关闭' : '启用'} ${esc(mount.name)}">${enabled ? '关闭' : '启用'}</button>` : ''}</dd>
      ${enabled ? `<dd class="mount-details"><span class="mount-address">${esc(mount.address)}</span>
        <p class="small muted mount-note">主机 ${esc(mount.host)} · 端口 ${esc(mount.port)} · 用户名 ${esc(mount.user)}</p>
        <p class="small muted mount-note">${mount.protocol === 'smb' ? '共享名' : '目录'} ${esc(mount.directory)} · ${esc(mount.connection_mode)}${mount.passive_ports ? ` · 数据端口 ${esc(mount.passive_ports)}` : ''}</p>
        <p class="small muted mount-note">密码填写启用时设置的共享密码。</p></dd>` : mount.error && isAdmin() ? `<dd class="mount-details small is-error">${esc(mount.error)}</dd>` : ''}
      </div>`;
  }).join('');
}

function mountMessage(text, error = false) {
  const status = $('mount-status');
  status.textContent = text;
  status.hidden = !text;
  status.classList.toggle('is-error', error);
}

async function toggleMount(button) {
  const mount = mountConfigs.find(item => item.protocol === button.dataset.mountProtocol);
  if (!mount || button.disabled || mountBusy) return;
  if (mount.enabled) {
    mountBusy = true;
    button.disabled = true;
    try {
      const data = await api(`/api/mounts/${mount.protocol}`, {method:'POST', body:JSON.stringify({enabled:false})});
      renderMounts(data.mounts);
      mountMessage(`已关闭 ${mount.name}`);
      $('mount-list').querySelector(`[data-mount-protocol="${mount.protocol}"]`)?.focus();
    } catch(error) { mountMessage(error.message, true); }
    finally { button.disabled = false; mountBusy = false; }
    return;
  }
  mountProtocol = mount.protocol;
  const form = $('mount-form');
  form.reset();
  form.elements.host.value = mount.host;
  form.elements.port.value = mount.port;
  form.elements.user.value = mount.user;
  form.elements.password.required = !mount.has_password;
  $('mount-dialog-title').textContent = `启用 ${mount.name}`;
  $('mount-dialog-note').textContent = mount.protocol === 'ftp' && mount.name === 'FTP'
    ? '普通 FTP 明文传输，仅在可信局域网使用。' : '仅在局域网开放只读曲库。';
  $('mount-password-note').textContent = mount.has_password ? '密码留空可继续使用之前的共享密码。' : '请设置一个至少 8 字节的独立共享密码。';
  $('mount-form-error').hidden = true;
  mountDialog.showModal();
}

async function saveMountConfig() {
  const protocol = mountProtocol;
  const form = $('mount-form');
  const button = $('mount-enable');
  const errorText = $('mount-form-error');
  if (!protocol || button.disabled || mountBusy) return;
  const input = Object.fromEntries(new FormData(form));
  button.disabled = true;
  mountBusy = true;
  $('mount-cancel').disabled = true;
  button.textContent = '正在启用…';
  errorText.hidden = true;
  try {
    const data = await api(`/api/mounts/${protocol}`, {method:'POST', body:JSON.stringify({...input,port:Number(input.port),enabled:true})});
    mountDialog.close();
    renderMounts(data.mounts);
    const mount = data.mounts.find(item => item.protocol === protocol);
    mountMessage(`已启用 ${mount.name}`);
    $('mount-list').querySelector(`[data-mount-protocol="${protocol}"]`)?.focus();
  } catch(error) {
    errorText.textContent = error.message;
    errorText.hidden = false;
  } finally {
    button.disabled = false;
    button.textContent = '启用共享';
    mountBusy = false;
    $('mount-cancel').disabled = false;
  }
}

mountDialog.addEventListener('close', () => { $('mount-form').elements.password.value = ''; });
mountDialog.addEventListener('cancel', event => { if(mountBusy) event.preventDefault(); });

async function loadUsers() {
  try {
    const list = await api('/api/users');
    $('user-list').innerHTML = list.map(u => `<div class="admin-record">
      <strong>${esc(u.username)}</strong><span class="badge">${ROLE_LABELS[u.role] || esc(u.role)}</span>
      ${u.id === me.id ? '<span class="small muted">当前账号</span>' : `<button class="btn danger small" onclick="deleteUser(${u.id},this)">删除</button>`}</div>`).join('');
  } catch(error) {
    $('user-list').textContent = error.message;
  }
}

async function submitAdminForm(form, send, success) {
  await adminOperation(form.querySelector('button[type="submit"]'), async () => {
    await send();
    form.reset();
    await success();
  });
}

async function adminOperation(button, action) {
  if(button.disabled) return;
  button.disabled = true;
  button.setAttribute('aria-busy','true');
  try { await action(); }
  catch(error) { toast(error.message); }
  finally {
    button.disabled = false;
    button.removeAttribute('aria-busy');
  }
}

async function createUser(form) {
  const body = JSON.stringify({username:$('new-user').value,password:$('new-pass').value,role:$('new-role').value});
  await submitAdminForm(form, () => api('/api/users',{method:'POST',body}), async () => {toast('账号已创建');await loadUsers()});
}

async function deleteUser(id, button) {
  const user = button.closest('.admin-record').querySelector('strong').textContent;
  if(!await confirmAction(`删除账号「${user}」？`)) return;
  await adminOperation(button, async () => {await api('/api/users/'+id,{method:'DELETE'});toast('账号已删除');await loadUsers()});
}

async function changePassword(form) {
  const body = JSON.stringify({old:$('old-pass').value,new:$('chg-pass').value});
  await submitAdminForm(form, () => api('/api/password',{method:'POST',body}), () => toast('密码已修改'));
}

async function loadIPRules() {
  try {
    const list = await api('/api/ip-rules');
    $('ip-rules').innerHTML = list.length ? list.map(r => `<div class="admin-record">
      <strong>${esc(r.ip)}</strong><span class="badge ${r.kind === 'allow' ? 'good' : 'bad'}">${r.kind === 'allow' ? '白名单' : '黑名单'}</span>
      <button class="btn danger small" onclick="deleteIPRule(${r.id},this)">删除</button></div>`).join('') : '<p class="muted small">暂无规则</p>';
  } catch(error) {
    $('ip-rules').textContent = error.message;
  }
}

async function addIPRule(form) {
  const body = JSON.stringify({ip:$('ip-input').value.trim(),kind:$('ip-kind').value});
  await submitAdminForm(form, () => api('/api/ip-rules',{method:'POST',body}), async () => {toast('规则已添加');await loadIPRules()});
}

async function deleteIPRule(id, button) {
  await adminOperation(button, async () => {await api('/api/ip-rules/'+id,{method:'DELETE'});toast('规则已删除');await loadIPRules()});
}

const AUDIT_ACTIONS = {
  share_setting:'修改曲库挂载',
  program_update:'更新程序',
  login:'登录', login_fail:'登录失败', login_locked:'登录锁定', settings:'修改设置',
  playlist_import:'导入歌单', playlist_delete:'删除歌单', source_import:'导入音源', source_delete:'删除音源',
  source_update:'更新音源', user_create:'创建账号', password_change:'修改密码', ip_rule_add:'添加 IP 规则',
  ip_blocked:'拒绝访问', dav_delete:'删除 WebDAV 文件', dav_put:'写入 WebDAV 文件'
};

async function loadLogs() {
  if(logsLoading) return;
  logsLoading = true;
  const refresh = $('audit-refresh');
  const clear = $('audit-clear');
  refresh.disabled = true;
  refresh.textContent = '刷新中…';
  try {
    const list = await api('/api/audit');
    $('audit-count').textContent = `${list.length} 条记录`;
    clear.disabled = !list.length;
    $('audit-list').innerHTML = list.length ? `<div class="admin-list audit-results">
      <div class="audit-columns admin-columns" aria-hidden="true"><span>时间</span><span>账号与 IP</span><span>事件与详情</span></div>
      <ol class="admin-list-rows" aria-label="审计记录">${list.map(log => {
        const when = new Date(log.ts * 1000);
        return `<li class="audit-row audit-columns">
          <time datetime="${when.toISOString()}"><span>${adminDate.format(when)}</span><span class="small muted">${adminTime.format(when)}</span></time>
          <div class="audit-actor"><strong>${esc(log.user || '—')}</strong><span class="small muted">${esc(log.ip || '—')}</span></div>
          <div class="audit-event"><strong title="${esc(log.action)}">${esc(AUDIT_ACTIONS[log.action] || log.action)}</strong>
          ${log.detail ? `<p class="small muted">${esc(log.detail)}</p>` : ''}</div>
        </li>`;
      }).join('')}</ol></div>` : '<p class="empty">暂无日志</p>';
  } catch(error) {
    toast(error.message);
  } finally {
    refresh.disabled = false;
    refresh.textContent = '刷新';
    logsLoading = false;
  }
}

async function clearLogs() {
  if(!await confirmAction('清空全部审计日志？','清空日志')) return;
  try {
    $('audit-clear').disabled = true;
    await api('/api/audit',{method:'DELETE'});
    toast('日志已清空');
    await loadLogs();
  } catch(error) {
    $('audit-clear').disabled = false;
    toast(error.message);
  }
}
