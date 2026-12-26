let discoveryData = null;
let discoveryLoad = null;
let discoveryUpdated = 0;
let discoveryPlatform = 'all';
let discoveryExpanded = {charts:false,recommendations:false};
let discoveryPreview = null;
let discoveryDetailTracks = [];

const DISCOVERY_SECTIONS = {
  charts:{section:'discover-charts',cards:'discover-chart-cards',empty:'暂无可用榜单'},
  recommendations:{section:'discover-recommendations',cards:'discover-recommendation-cards',empty:'暂无推荐歌单'}
};

function discoveryStatus(message, retry = false) {
  const status = $('discover-status');
  status.hidden = !message;
  status.textContent = message;
  if(retry) {
    const button = document.createElement('button');
    button.className = 'btn ghost small';
    button.textContent = '重试';
    button.addEventListener('click',() => loadDiscovery(true));
    status.append(button);
  }
}

async function loadDiscovery(force = false) {
  if(discoveryLoad) return discoveryLoad;
  if(!force && discoveryData && Date.now()-discoveryUpdated < 60_000) {
    renderDiscovery();
    return;
  }
  if(!discoveryData) discoveryStatus('正在加载榜单和推荐…');
  discoveryLoad = api('/api/discover').then(data => {
    discoveryData = data;
    discoveryUpdated = Date.now();
    renderDiscovery();
  }).catch(error => {
    discoveryStatus(`发现内容加载失败：${error.message}`,true);
  }).finally(() => {discoveryLoad = null});
  return discoveryLoad;
}

function filterDiscovery(platform) {
  discoveryPlatform = platform;
  discoveryExpanded = {charts:false,recommendations:false};
  document.querySelectorAll('[data-discover-platform]').forEach(button =>
    button.setAttribute('aria-pressed',button.dataset.discoverPlatform===platform));
  if(discoveryData) renderDiscovery();
}

function expandDiscovery(section) {
  discoveryExpanded[section] = !discoveryExpanded[section];
  renderDiscovery();
  document.querySelector(`#${DISCOVERY_SECTIONS[section].section} .discover-section-head button`).focus();
}

function visibleDiscoverItems(section) {
  return (discoveryData[section] || []).filter(item => discoveryPlatform==='all'||item.platform===discoveryPlatform);
}

function renderDiscovery() {
  const unavailable = discoveryData.unavailable || [];
  const relevant = discoveryPlatform==='all' ? unavailable : unavailable.filter(name => name.startsWith(PLATFORM[discoveryPlatform]));
  discoveryStatus(relevant.length ? `${relevant.join('、')}暂时不可用` : '', Boolean(relevant.length));
  const charts = visibleDiscoverItems('charts');
  const picks = discoveryPlatform==='all' ? [...new Set(charts.map(item=>item.platform))].map(platform=>charts.find(item=>item.platform===platform)) : charts.slice(0,2);
  const featured = $('discover-featured');
  featured.hidden = picks.length===0;
  featured.innerHTML = picks.map(item => discoveryCard(item,true)).join('');
  for(const [key,{section,cards,empty}] of Object.entries(DISCOVERY_SECTIONS)) {
    const items = visibleDiscoverItems(key);
    const parent = $(section);
    const button = parent.querySelector('button');
    button.hidden = items.length <= 6;
    button.textContent = discoveryExpanded[key] ? '收起' : '查看更多';
    button.setAttribute('aria-expanded',Boolean(discoveryExpanded[key]));
    $(cards).classList.toggle('is-expanded',Boolean(discoveryExpanded[key]));
    $(cards).innerHTML = items.length ? (discoveryExpanded[key] ? items : items.slice(0,6)).map(item=>discoveryCard(item)).join('') : `<p class="empty">${empty}</p>`;
  }
}

function discoveryCard(item, featured = false) {
  const subtitle = item.count>0 ? `${PLATFORM[item.platform]} · ${item.count} 首` : PLATFORM[item.platform];
  return `<button type="button" class="card ${featured?'discover-pick':'discover-card'}" data-platform="${esc(item.platform)}" data-kind="${esc(item.kind)}" data-id="${esc(item.id)}" title="${esc(item.name)}" onclick="openDiscoveryPlaylist(this.dataset)">
    <span class="card-cover"><span aria-hidden="true">♫</span>${coverMarkup(item.cover)}</span>
    <span class="discover-card-text"><span class="t">${esc(item.name)}</span><span class="s">${esc(subtitle)}</span></span>
  </button>`;
}

function cancelDiscoveryPreview() {
  discoveryPreview?.controller.abort();
  discoveryPreview = null;
}

async function openDiscoveryPlaylist(selection, restore = false) {
  cancelDiscoveryPreview();
  const {platform,kind,id} = selection;
  const route = `discovery/${platform}/${kind}/${id}`;
  const request = {platform,kind,id,controller:new AbortController(),savedId:0};
  discoveryPreview = request;
  discoveryDetailTracks = [];
  $('discovery-detail-title').textContent = '正在加载曲目…';
  $('discovery-detail-summary').textContent = '';
  $('discovery-detail-actions').hidden = true;
  $('discovery-detail-tracks').replaceChildren();
  setCover($('discovery-detail-cover'),'');
  nav('discovery-detail',{route,restore});
  try {
    const data = await api('/api/discover/'+[platform,kind,id].map(encodeURIComponent).join('/'),{signal:request.controller.signal});
    if(discoveryPreview!==request) return;
    request.savedId = data.saved_id;
    discoveryDetailTracks = data.tracks || [];
    $('discovery-detail-title').textContent = data.name;
    $('discovery-detail-summary').textContent = `${PLATFORM[platform]} · ${data.count>discoveryDetailTracks.length ? `预览 ${discoveryDetailTracks.length} / ${data.count} 首` : `${discoveryDetailTracks.length} 首`}`;
    $('discovery-import').textContent = request.savedId ? '打开我的歌单' : '导入我的歌单';
    $('discovery-import').disabled = false;
    setCover($('discovery-detail-cover'),data.cover);
    renderList($('discovery-detail-tracks'),discoveryDetailTracks,false);
    $('discovery-detail-actions').hidden = false;
  } catch(error) {
    if(discoveryPreview!==request) return;
    $('discovery-detail-title').textContent = '暂时无法打开';
    $('discovery-detail-summary').textContent = error.message;
  }
}

async function saveDiscoveryPlaylist() {
  const preview = discoveryPreview;
  if(!preview) return;
  if(preview.savedId) {openPlaylist(preview.savedId);return}
  const button = $('discovery-import');
  if(button.disabled) return;
  button.disabled = true;
  button.textContent = '导入中…';
  try {
    const result = await api('/api/playlists/import',{method:'POST',body:JSON.stringify({input:preview.id,platform:preview.platform,kind:preview.kind})});
    toast(`已导入「${result.name}」${result.count} 首`);
    if(discoveryPreview===preview) {
      preview.savedId = result.id;
      openPlaylist(result.id);
    }
  } catch(error) {
    toast(error.message);
  } finally {
    if(discoveryPreview===preview) {
      button.disabled = false;
      button.textContent = preview.savedId ? '打开我的歌单' : '导入我的歌单';
    }
  }
}
