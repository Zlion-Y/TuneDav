const $=id=>document.getElementById(id);
const audio=$('audio');
let me=null,settings={},mode='online';
let queue=[],qIndex=-1,playMode='order'; // order|loop|shuffle|single
let currentPlaylistTracks=[],currentPlaylistId=0,localTracksCache=[];
let lyricLines=[],lyricIdx=-1,fsView='lyrics';
const PLATFORM={wy:'网易云',kg:'酷狗'};
const PAGES=new Set(['discover','discovery-detail','playlists','playlist-detail','local','favorites','sources','settings','logs']);
const trackKey=t=>t?.id ? `id:${t.id}` : `${t?.platform}:${t?.platform_id}`;
const reducedMotion=matchMedia('(prefers-reduced-motion: reduce)');
let activePlayback=null, searchRequest=null, fullFocus=null, playlistRequest=0, resumeVolume=.9;
const isAdmin=()=>me?.role==='admin';

function toast(msg){const t=$('toast'), player=$('fs-player');
  const container=player.open?player:document.body;
  if(t.parentElement!==container)container.append(t);
  t.textContent=msg;t.classList.add('show');
  clearTimeout(t._h);t._h=setTimeout(()=>t.classList.remove('show'),2600)}
async function api(path,opts={}){
  const r=await fetch(path,{headers:{'Content-Type':'application/json'},...opts});
  const data=await r.json().catch(()=>({}));
  if(!r.ok)throw new Error(data.error||('HTTP '+r.status));
  return data;
}
const esc=s=>String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const fmt=s=>{s=Math.max(0,Math.floor(Number.isFinite(s)?s:0));return Math.floor(s/60)+':'+String(s%60).padStart(2,'0')};
function coverURL(t){return t.id?('/api/cover/'+t.id):(t.cover||'')}

async function doLogin(){
  const button=$('li-submit'), error=$('li-err');
  if(button.disabled)return;
  button.disabled=true;
  button.textContent='登录中…';
  error.hidden=true;
  try{
    await api('/api/login',{method:'POST',body:JSON.stringify({
      username:$('li-user').value,password:$('li-pass').value})});
    await loadSession();
  }catch(e){error.textContent=e.message;error.hidden=false}
  finally{button.disabled=false;button.textContent='登录'}
}
async function loadSession(){
  const d=await api('/api/me');
  me=d.user;settings=d.settings;enterApp(d.mounts);
}
function enterApp(mounts){
  $('login').style.display='none';
  $('app').style.display='flex';
  $('sidebar-role').textContent=ROLE_LABELS[me.role]||me.role;
  document.querySelectorAll('[data-admin]').forEach(el=>el.hidden=!isAdmin());
  renderMounts(mounts);
  updatePlayIcons();
  updateModeIcons();
  updateVolume();
  restoreRoute();
}
async function doLogout(){
  const button=$('logout-button');
  if(button.disabled)return;
  button.disabled=true;
  try{
    await api('/api/logout',{method:'POST'});
    history.replaceState(null,'',location.pathname+location.search);
    location.reload();
  }catch(error){
    button.disabled=false;
    toast(error.message);
  }
}
function toggleNav(show=!$('app').classList.contains('nav-open')){
  $('app').classList.toggle('nav-open',show);
  $('nav-toggle').setAttribute('aria-expanded',show);
}
function confirmAction(message, action='删除'){
  const dialog=$('confirm-dialog');
  if(dialog.open)return Promise.resolve(false);
  $('confirm-description').textContent=message;
  $('confirm-submit').textContent=action;
  dialog.returnValue='';
  return new Promise(resolve=>{
    dialog.addEventListener('close',()=>resolve(dialog.returnValue==='confirm'),{once:true});
    dialog.showModal();
  });
}
function canOpenPage(page){
  return PAGES.has(page)&&((page!=='sources'&&page!=='logs')||isAdmin());
}
function saveRoute(route,replace=false){
  const url=new URL(location.href);
  url.hash=route==='discover'?'':route;
  if(url.href===location.href&&history.state?.mode===mode)return;
  if(replace)history.replaceState({mode},'',url);
  else history.pushState({mode},'',url);
}
function restoreRoute(){
  if(!me)return;
  if($('fs-player').open)closeFull();
  const fragment=location.hash.slice(1);
  const separator=fragment.indexOf('?');
  const route=separator<0?fragment:fragment.slice(0,separator);
  const params=new URLSearchParams(separator<0?'':fragment.slice(separator+1));
  const searchPlatform=params.get('platform');
  const query=params.get('q')?.trim();
  const restoreMode=history.state?.mode||(route==='local'?'local':'online');
  applyMode((route==='search'?searchPlatform:restoreMode)==='local'?'local':'online');
  if(route==='search'&&query){
    $('search-q').value=query;
    $('search-platform').value=PLATFORM[searchPlatform]?searchPlatform:'all';
    doSearch(true);
    return;
  }
  const playlist=/^playlists\/([1-9][0-9]*)$/.exec(route);
  if(playlist){openPlaylist(playlist[1],true);return}
  const discovery=/^discovery\/(wy|kg)\/(rank|playlist)\/([0-9]{1,20})$/.exec(route);
  if(discovery){openDiscoveryPlaylist({platform:discovery[1],kind:discovery[2],id:discovery[3]},true);return}
  if(canOpenPage(route)&&!['playlist-detail','discovery-detail'].includes(route))nav(route,{restore:true});
  else{
    nav('discover',{restore:true});
    if(fragment)saveRoute('discover',true);
  }
}
function nav(page,{route=page,restore=false}={}){
  if(!canOpenPage(page))return;
  toggleNav(false);
  if(page!=='playlist-detail')playlistRequest++;
  if(page!=='discovery-detail')cancelDiscoveryPreview();
  if(route==='discover')resetSearch();
  else if(page!=='discover')searchRequest?.abort();
  if(!restore)saveRoute(route);
  document.querySelectorAll('.page').forEach(el=>el.classList.toggle('on',el.id==='page-'+page));
  document.querySelectorAll('.nav-item').forEach(el=>{
    const selected=el.dataset.page===(page==='playlist-detail'?'playlists':page==='discovery-detail'?'discover':page);
    el.classList.toggle('on',selected);
    if(selected)el.setAttribute('aria-current','page');else el.removeAttribute('aria-current');
  });
  $('content').scrollTop=0;
  if(page==='playlists'||route==='discover')loadPlaylists();
  if(route==='discover')loadDiscovery();
  if(page==='local')loadLocal();
  if(page==='favorites')loadFavorites();
  if(page==='sources'&&isAdmin())loadSources();
  if(page==='settings'&&isAdmin()){renderSettings();loadUsers();loadIPRules();loadProgramVersion()}
  if(page==='logs'&&isAdmin())loadLogs();
}
function applyMode(m){
  mode=m;
  $('mode-online').classList.toggle('on',m==='online');
  $('mode-local').classList.toggle('on',m==='local');
  $('mode-online').setAttribute('aria-pressed',m==='online');
  $('mode-local').setAttribute('aria-pressed',m==='local');
  $('search-platform').hidden=m==='local';
  $('search-q').placeholder=m==='local'?'搜索本地音乐':'搜索歌曲、歌手';
}
function setMode(m){
  applyMode(m);
  if(m==='local')resetSearch();
  nav(m==='local'?'local':'discover');
}
function setCover(img, src){
  img.hidden=true;
  if(!src){img.removeAttribute('src');return}
  img.onload=()=>{img.hidden=false};
  img.onerror=()=>{img.hidden=true};
  img.src=src;
  if(img.complete&&img.naturalWidth)img.hidden=false;
}
function coverMarkup(src,cls=''){
  return src?`<img class="${cls}" src="${esc(src)}" loading="lazy" alt="" onerror="this.hidden=true">`:'';
}
function trackTable(tracks,showPlatform){
  if(!tracks.length)return '<div class="empty">暂无歌曲</div>';
  const rows=tracks.map((t,i)=>{
    const unavailable=t.mode==='online'&&!PLATFORM[t.platform];
    const playing=qIndex>=0&&trackKey(queue[qIndex])===trackKey(t);
    const favorite=t.id?`<button class="icon-btn" aria-label="${t.fav?'取消收藏':'收藏'}" title="${t.fav?'取消收藏':'收藏'}" aria-pressed="${Boolean(t.fav)}" onclick="event.stopPropagation();toggleFav(${t.id},${!t.fav})">${t.fav?'♥':'♡'}</button>`:'';
    return `<tr class="track ${playing?'playing':''}" data-track="${esc(trackKey(t))}" ${unavailable?'':'onclick="playFromList('+i+',this)"'}>
      <td class="track-art"><div class="td-cover" aria-hidden="true">♫${coverMarkup(coverURL(t))}</div></td>
      <td>${unavailable?esc(t.name):`<button class="track-name" title="${esc(t.name)}" onclick="event.stopPropagation();playFromList(${i},this)">${esc(t.name)}</button>`}
        <span class="muted track-artist-inline" title="${esc(t.artist)}">${esc(t.artist)}</span></td>
      <td class="muted track-artist" title="${esc(t.artist)}">${esc(t.artist)}</td><td class="muted track-album" title="${esc(t.album)}">${esc(t.album)}</td>
      ${showPlatform?`<td class="track-platform muted">${PLATFORM[t.platform]||(t.mode==='local'?'本地':'旧平台')}</td>`:''}
      <td class="muted track-duration">${t.duration>0?fmt(t.duration):'—'}</td>
      <td class="track-tools"><div class="track-actions">${unavailable?'':`<button class="icon-btn" aria-label="加入队列" title="加入队列" onclick="event.stopPropagation();queueTrack(${i},this)">＋</button>`}${favorite}</div></td></tr>`;
  });
  return `<table class="tracks"><thead><tr><th scope="col" class="track-art"><span class="sr-only">封面</span></th><th scope="col">歌曲</th><th scope="col" class="track-artist">歌手</th><th scope="col" class="track-album">专辑</th>${showPlatform?'<th scope="col" class="track-platform">平台</th>':''}<th scope="col" class="track-duration">时长</th><th scope="col" class="track-tools"><span class="sr-only">操作</span></th></tr></thead><tbody>${rows.join('')}</tbody></table>`;
}
function renderList(el,tracks,showPlatform=true){
  el._tracks=tracks||[];
  el.classList.add('track-list');
  el.innerHTML=trackTable(el._tracks,showPlatform);
}
function playableTrack(t){return t&&(t.mode==='local'||Boolean(PLATFORM[t.platform]));}
function playFromList(i,el){
  const list=el.closest('.track-list')?._tracks||[];
  const selected=list[i];
  if(!playableTrack(selected))return;
  queue=list.filter(playableTrack);
  playIndex(queue.indexOf(selected));
}
function queueTrack(i,el){
  const t=el.closest('.track-list')?._tracks[i];
  if(!playableTrack(t))return;
  queue.push(t);
  renderQueue();
  toast('已加入播放队列');
}
let searchTracks=[],favTracks=[];
function showSearch(show){
  $('discover-home').hidden=show;
  $('discover-library').hidden=show;
  $('search-heading').hidden=!show;
  $('search-result').hidden=!show;
}
function resetSearch(){
  searchRequest?.abort();
  searchRequest=null;
  $('search-q').value='';
  showSearch(false);
}
async function doSearch(restore=false){
  const q=$('search-q').value.trim();
  if(!q){$('search-q').focus();return}
  searchRequest?.abort();
  const request=new AbortController();
  searchRequest=request;
  const platform=mode==='local'?'local':$('search-platform').value;
  const params=new URLSearchParams({q,platform});
  nav('discover',{route:`search?${params}`,restore});
  showSearch(true);
  $('search-result').innerHTML='<div class="empty">搜索中…</div>';
  try{
    const response=await fetch('/api/search?'+params,{signal:request.signal});
    const data=await response.json();
    if(!response.ok)throw new Error(data.error||`HTTP ${response.status}`);
    if(request.signal.aborted)return;
    searchTracks=data;
    renderList($('search-result'),data,platform!=='local');
    const failed=response.headers.get('X-TuneDav-Search-Failed');
    if(failed)toast(failed.split(',').map(code=>PLATFORM[code.trim()]).filter(Boolean).join('、')+'暂时不可用');
  }catch(error){
    if(!request.signal.aborted)$('search-result').innerHTML=`<div class="empty">${esc(error.message)}</div>`;
  }
}
function renderPlaylistCards(list,el){
  el.innerHTML=list.length?list.map(p=>`<button class="card" onclick="openPlaylist(${p.id})">
    <span class="card-cover"><span aria-hidden="true">♫</span>${coverMarkup(p.cover)}</span>
    <div class="t">${esc(p.name)}</div>
    <div class="s">${PLATFORM[p.platform]||'旧平台'} · ${p.track_count} 首</div></button>`).join(''):
    '<div class="empty">还没有歌单</div>';
}
async function loadPlaylists(){
  try{
    const list=await api('/api/playlists');
    renderPlaylistCards(list,$('playlist-cards'));
    const supported=list.filter(p=>PLATFORM[p.platform]);
    renderPlaylistCards(supported.slice(0,6),$('discover-cards'));
  }catch(e){toast(e.message)}
}
async function importPlaylist(){
  const field=$('import-input'), button=$('import-submit');
  const input=field.value.trim();
  if(!input){field.focus();return}
  if(button.disabled)return;
  button.disabled=true;
  button.textContent='导入中…';
  try{
    const d=await api('/api/playlists/import',{method:'POST',body:JSON.stringify({input,platform:$('import-platform').value})});
    field.value='';
    toast(`已导入「${d.name}」${d.count} 首`);
    openPlaylist(d.id);
  }catch(e){toast(e.message)}
  finally{button.disabled=false;button.textContent='导入歌单'}
}
async function openPlaylist(id,restore=false){
  const request=++playlistRequest;
  const route=`playlists/${id}`;
  if(restore){
    $('pd-title').textContent='正在加载歌单…';
    $('pd-summary').textContent='';
    setCover($('pd-cover'),'');
    $('pd-tracks').replaceChildren();
    $('pd-actions').hidden=true;
    nav('playlist-detail',{route,restore:true});
  }
  try{
    const d=await api('/api/playlists/'+id);
    if(request!==playlistRequest)return;
    currentPlaylistId=id;currentPlaylistTracks=d.tracks||[];
    $('pd-title').textContent=d.playlist.name;
    $('pd-summary').textContent=`${PLATFORM[d.playlist.platform]||'旧平台'} · ${currentPlaylistTracks.length} 首`;
    setCover($('pd-cover'),d.playlist.cover);
    $('pd-quality').value=d.playlist.quality||'';
    $('pd-play').disabled=!PLATFORM[d.playlist.platform];
    $('pd-refresh').disabled=!PLATFORM[d.playlist.platform];
    $('pd-refresh').textContent='刷新同步';
    $('pd-more').open=false;
    $('pd-actions').hidden=false;
    renderList($('pd-tracks'),currentPlaylistTracks);
    nav('playlist-detail',{route,restore});
  }catch(e){
    if(request!==playlistRequest)return;
    if(restore){nav('playlists',{restore:true});saveRoute('playlists',true)}
    toast(e.message);
  }
}
async function playlistAction(action){
  if(action==='delete'){
    $('pd-more').open=false;
    if(!await confirmAction('确定删除这个歌单？'))return;
  }
  const refresh=$('pd-refresh');
  if(action==='refresh'){refresh.disabled=true;refresh.textContent='同步中…'}
  try{
    await api(`/api/playlists/${currentPlaylistId}/${action}`,{method:'POST',body:'{}'});
    toast('完成');
    if(action==='delete')nav('playlists');else openPlaylist(currentPlaylistId);
  }catch(e){
    if(action==='refresh'){refresh.disabled=false;refresh.textContent='刷新同步'}
    toast(e.message);
  }
}
async function playlistQuality(){
  try{await api(`/api/playlists/${currentPlaylistId}/rename`,{method:'POST',body:JSON.stringify({quality:$('pd-quality').value})});toast('音质已设置')}catch(e){toast(e.message)}
}

/* 本地 */
async function loadLocal(){
  try{
    const dirs=isAdmin()?await api('/api/local/dirs'):[];
    $('local-dirs').innerHTML=dirs.length?dirs.map(d=>`
      <div class="form-row"><span style="flex:1">${esc(d.path)}
      <span class="muted small">${d.track_count} 首</span></span>
      <button class="btn ghost small" onclick="localAction(${d.id},'scan')">重新扫描</button>
      <button class="btn danger small" onclick="localAction(${d.id},'delete')">移除</button></div>`).join('')
      :'<p class="muted small">未添加目录</p>';
    localTracksCache=await api('/api/local/tracks')||[];
    $('local-count').textContent='共 '+localTracksCache.length+' 首';
    renderList($('local-tracks'),localTracksCache,false);
  }catch(e){toast(e.message)}
}
async function addLocalDir(){
  const path=$('local-path').value.trim();if(!path)return;
  toast('扫描中…');
  try{const d=await api('/api/local/dirs',{method:'POST',body:JSON.stringify({path})});
    toast('扫描完成，'+d.count+' 首');loadLocal()}catch(e){toast(e.message)}
}
async function localAction(id,action){
  try{await api(`/api/local/dirs/${id}/${action}`,{method:'POST',body:'{}'});
    toast('完成');loadLocal()}catch(e){toast(e.message)}
}
async function loadFavorites(){
  try{favTracks=await api('/api/favorites')||[];
    renderList($('fav-tracks'),favTracks)}catch(e){toast(e.message)}
}
async function toggleFav(id,fav){
  try{await api('/api/fav',{method:'POST',body:JSON.stringify({track_id:id,fav})});
    for(const t of queue){if(t.id===id)t.fav=fav}
    $('fs-fav').setAttribute('aria-pressed',Boolean(queue[qIndex]?.fav));
    $('fs-fav').style.color=queue[qIndex]?.fav?'var(--accent)':'';
    toast(fav?'已收藏':'已取消收藏');
    if($('page-favorites').classList.contains('on'))loadFavorites();
    if(currentPlaylistId&&$('page-playlist-detail').classList.contains('on'))openPlaylist(currentPlaylistId);
  }catch(e){toast(e.message)}
}
function toggleFavCurrent(){
  const t=queue[qIndex];if(!t||!t.id)return;
  toggleFav(t.id,!t.fav);
}

/* 播放器 */
function playAll(tracks){
  const list=(tracks||[]).filter(playableTrack);
  if(!list.length)return toast('没有可排入队列的歌曲');
  queue=list;
  playIndex(0);
}
function playIndex(i){
  if(i<0||i>=queue.length)return;
  activePlayback?.controller.abort();
  qIndex=i;
  const track=queue[i];
  const playback={track,controller:new AbortController(),retry:false,loading:true,position:0};
  activePlayback=playback;
  audio.pause();
  audio.removeAttribute('src');
  audio.load();
  $('pb-quality').hidden=true;
  updateNowPlaying(track);
  renderQueue();
  updateProgress();
  loadLyric(playback);
  startAudio(playback);
}
async function startAudio(playback){
  const {track,controller}=playback;
  const attempt=(playback.attempt||0)+1;
  playback.attempt=attempt;
  const isCurrent=()=>activePlayback===playback&&playback.attempt===attempt;
  playback.loading=true;
  setPlayStatus(playback.retry?'正在重新获取音频…':'正在解析音频…');
  try{
    const data=await api('/api/play',{method:'POST',signal:controller.signal,body:JSON.stringify({
      track_id:track.id||0,track:track.id?undefined:track,next:queue[qIndex+1],refresh:playback.retry,proxy:playback.retry
    })});
    if(!isCurrent())return;
    audio.src=data.url;
    $('pb-quality').textContent=data.quality||'';
    $('pb-quality').hidden=!data.quality;
    if(data.source)$('pb-quality').title=`音源：${data.source}`;
    else $('pb-quality').removeAttribute('title');
    await audio.play();
    if(!isCurrent())return;
    setPlayStatus('');
  }catch(error){
    if(!isCurrent()||error.name==='AbortError')return;
    if(error.name==='NotAllowedError'){
      setPlayStatus('点击播放继续');
    }else{
      setPlayStatus('播放失败');
      toast(error.name==='NotSupportedError'?'浏览器无法解码此音频':error.message);
    }
  }finally{
    if(isCurrent()){playback.loading=false;updatePlayIcons()}
  }
}
function setPlayStatus(status){
  $('play-status').textContent=status;
  $('playerbar').classList.toggle('is-loading',Boolean(activePlayback?.loading&&status));
  $('pb-artist').textContent=status||activePlayback?.track.artist||'';
}
function updateNowPlaying(t){
  $('pb-name').textContent=t.name;
  $('fs-title').textContent=t.name;
  $('fs-artist').textContent=t.artist||'';
  const cover=coverURL(t);
  setCover($('pb-cover'),cover);
  setCover($('fs-cover'),cover);
  const bg=$('fs-bg');
  bg.classList.remove('show');
  setCover(bg,cover);
  if(cover){
    bg.onload=()=>{bg.hidden=false;bg.classList.add('show')};
    if(bg.complete&&bg.naturalWidth)bg.classList.add('show');
  }
  $('fs-fav').hidden=!t.id;
  $('fs-fav').style.color=t.fav?'var(--accent)':'';
  $('fs-fav').setAttribute('aria-pressed',Boolean(t.fav));
  document.title=t.artist?`${t.name} · ${t.artist} | TuneDav`:`${t.name} | TuneDav`;
  if('mediaSession' in navigator){
    try{navigator.mediaSession.metadata=new MediaMetadata({title:t.name,artist:t.artist||'',album:t.album||'',artwork:cover?[{src:new URL(cover,location.href).href}]:[]})}catch{}
  }
}
async function loadLyric(playback){
  const {track,controller}=playback;
  lyricLines=[];lyricIdx=-1;renderLyric();
  try{
    const data=await api('/api/lyric',{method:'POST',signal:controller.signal,body:JSON.stringify({track_id:track.id||0,track:track.id?undefined:track})});
    if(activePlayback===playback){lyricLines=data.lines||[];renderLyric();syncLyric()}
  }catch{}
}
function renderLyric(){
  const el=$('fs-lrc');
  el.dataset.centered='';
  if(!lyricLines.length){el.innerHTML='<div class="lrc-empty">暂无歌词</div>';return}
  el.innerHTML=lyricLines.map((line,i)=>`<button class="fs-lrc-line" data-i="${i}" onclick="seekTo(lyricLines[${i}].time)">${esc(line.text)||'·'}</button>`).join('');
}
function syncLyric(){
  if(!lyricLines.length)return;
  const now=audio.currentTime;
  let low=0,high=lyricLines.length;
  while(low<high){const mid=(low+high)>>>1;if(lyricLines[mid].time<=now)low=mid+1;else high=mid}
  const idx=low-1,lines=$('fs-lrc').children;
  if(idx!==lyricIdx){
    for(let i=Math.max(0,lyricIdx-2);i<=Math.min(lines.length-1,lyricIdx+2);i++)lines[i].className='fs-lrc-line';
    lyricIdx=idx;
    if(idx>=0){
      for(let i=Math.max(0,idx-2);i<=Math.min(lines.length-1,idx+2);i++){
        lines[i].className='fs-lrc-line '+(i===idx?'active':Math.abs(i-idx)===1?'b1':'b2');
      }
    }
  }
  const lyrics=$('fs-lrc');
  if(idx<0||fsView!=='lyrics'||!$('fs-player').classList.contains('open'))return;
  if(lyrics.dataset.centered===String(idx))return;
  lyrics.dataset.centered=idx;
  const row=lines[idx];
  lyrics.scrollTo({top:row.offsetTop-(lyrics.clientHeight-row.offsetHeight)/2,behavior:reducedMotion.matches?'auto':'smooth'});
}
function togglePlay(){
  if(activePlayback?.loading)return;
  if(!audio.getAttribute('src')||audio.error){if(queue.length)playIndex(Math.max(qIndex,0));return}
  if(audio.paused)audio.play().catch(()=>toast('暂时无法播放此音频'));
  else audio.pause();
}
function nextTrack(auto=false){
  if(!queue.length)return;
  if(auto&&playMode==='order'&&qIndex===queue.length-1){setPlayStatus('播放结束');return}
  let next=(qIndex+1)%queue.length;
  if(playMode==='shuffle'&&queue.length>1&&qIndex>=0)next=(qIndex+1+Math.floor(Math.random()*(queue.length-1)))%queue.length;
  playIndex(next);
}
function prevTrack(){
  if(!queue.length)return;
  if(audio.currentTime>3){seekTo(0);return}
  playIndex(qIndex<=0?queue.length-1:qIndex-1);
}
function seekTo(value){
  if(Number.isFinite(value)&&Number.isFinite(audio.duration))audio.currentTime=Math.max(0,Math.min(value,audio.duration));
}
function seekSlider(value){seekTo(Number(value)/1000*audio.duration)}
function setVolume(value){
  audio.volume=Number(value)/100;
  audio.muted=audio.volume===0;
  if(audio.volume>0)resumeVolume=audio.volume;
}
function toggleMute(){
  if(audio.muted||audio.volume===0){audio.volume=resumeVolume;audio.muted=false}
  else audio.muted=true;
}
function updateVolume(){
  const muted=audio.muted||audio.volume===0;
  $('pb-volume').value=muted?0:audio.volume*100;
  $('pb-mute').setAttribute('aria-label',muted?'取消静音':'静音');
  $('pb-mute').innerHTML=`<svg viewBox="0 0 24 24"><path d="M3 9v6h4l5 4V5L7 9z${muted?'m12 0 2 2 2-2 1 1-2 2 2 2-1 1-2-2-2 2-1-1 2-2-2-2z':'m13 0a5 5 0 010 6v-2a3 3 0 000-2z'}"/></svg>`;
  try{localStorage.setItem('tunedav-volume',String(resumeVolume));localStorage.setItem('tunedav-muted',String(muted))}catch{}
}
function updateProgress(){
  const duration=Number.isFinite(audio.duration)?audio.duration:0,time=audio.currentTime||0;
  let buffered=0;
  if(duration&&audio.buffered.length)buffered=audio.buffered.end(audio.buffered.length-1)/duration*100;
  for(const prefix of ['pb','fs']){
    $(prefix+'-elapsed').textContent=fmt(time);$(prefix+'-duration').textContent=fmt(duration);
    const slider=$(prefix==='pb'?'pb-progress':'fs-slider');
    slider.value=duration?time/duration*1000:0;
    slider.disabled=duration<=0;
    slider.style.setProperty('--position',`${Number(slider.value)/10}%`);
    slider.style.setProperty('--buffered',`${Math.max(buffered,Number(slider.value)/10)}%`);
  }
  syncLyric();
}
const ICON_PLAY='<svg viewBox="0 0 24 24"><path d="M8 5v14l11-7z"/></svg>';
const ICON_PAUSE='<svg viewBox="0 0 24 24"><path d="M6 5h4v14H6zm8 0h4v14h-4z"/></svg>';
function updatePlayIcons(){
  for(const id of ['pb-play','fs-play']){
    $(id).innerHTML=audio.paused?ICON_PLAY:ICON_PAUSE;
    $(id).setAttribute('aria-label',audio.paused?'播放':'暂停');
    $(id).setAttribute('aria-busy',Boolean(activePlayback?.loading));
  }
  if('mediaSession' in navigator)navigator.mediaSession.playbackState=audio.paused?'paused':'playing';
}
for(const event of ['timeupdate','durationchange','progress','emptied'])audio.addEventListener(event,updateProgress);
for(const event of ['play','pause'])audio.addEventListener(event,updatePlayIcons);
audio.addEventListener('volumechange',updateVolume);
audio.addEventListener('waiting',()=>{if(activePlayback&&!audio.paused)setPlayStatus('正在缓冲…')});
audio.addEventListener('playing',()=>setPlayStatus(''));
audio.addEventListener('ended',()=>nextTrack(true));
audio.addEventListener('loadedmetadata',()=>{if(activePlayback?.position>0){seekTo(activePlayback.position);activePlayback.position=0}});
audio.addEventListener('error',()=>{
  const playback=activePlayback;
  if(!playback||!audio.getAttribute('src')||audio.error?.code===1)return;
  if(playback.track.mode==='online'&&!playback.retry){
    playback.retry=true;playback.position=audio.currentTime;
    startAudio(playback);
  }else{setPlayStatus('播放失败');toast('音频读取失败，可重试或切换音源')}
});
try{
  resumeVolume=Math.max(.01,Math.min(1,Number(localStorage.getItem('tunedav-volume'))||.9));
  audio.volume=resumeVolume;
  audio.muted=localStorage.getItem('tunedav-muted')==='true';
}catch{audio.volume=.9}
if('mediaSession' in navigator){
  const actions={play:()=>{if(audio.paused)togglePlay()},pause:()=>audio.pause(),nexttrack:()=>nextTrack(),previoustrack:prevTrack,seekto:details=>seekTo(details.seekTime)};
  for(const [action,handler] of Object.entries(actions)){try{navigator.mediaSession.setActionHandler(action,handler)}catch{}}
}
const MODE_ICONS={
 order:'<svg viewBox="0 0 24 24"><path d="M3 6h18v2H3zm0 5h18v2H3zm0 5h18v2H3z"/></svg>',
 loop:'<svg viewBox="0 0 24 24"><path d="M17 2l4 4-4 4V7H8a3 3 0 00-3 3v1H3v-1a5 5 0 015-5h9zm-10 20l-4-4 4-4v3h9a3 3 0 003-3v-1h2v1a5 5 0 01-5 5H7z"/></svg>',
 shuffle:'<svg viewBox="0 0 24 24"><path d="M10.6 9.2L5.4 4H2v2h2.6l4.4 4.4zm2.8 5.6l-1.4 1.4 2.6 2.6H18v2.2l4-4-4-4v2.2h-2.6zM18 6h-3.4L6 14.6V17H2v2h5.4L18 8.4V10l4-4-4-4z" transform="scale(.95)"/></svg>',
 single:'<svg viewBox="0 0 24 24"><path d="M17 2l4 4-4 4V7H8a3 3 0 00-3 3v1H3v-1a5 5 0 015-5h9zm-10 20l-4-4 4-4v3h9a3 3 0 003-3v-1h2v1a5 5 0 01-5 5H7z"/><text x="10" y="15" font-size="7" fill="currentColor">1</text></svg>',
};
const MODE_NAMES={order:'顺序播放',loop:'列表循环',shuffle:'随机播放',single:'单曲循环'};
function cycleMode(){
  const modes=['order','loop','shuffle','single'];
  playMode=modes[(modes.indexOf(playMode)+1)%modes.length];
  updateModeIcons();
  toast(MODE_NAMES[playMode]);
}
function updateModeIcons(){
  audio.loop=playMode==='single';
  for(const id of ['pb-mode','fs-mode']){
    $(id).innerHTML=MODE_ICONS[playMode];
    $(id).title=MODE_NAMES[playMode];
    $(id).setAttribute('aria-label',`播放模式：${MODE_NAMES[playMode]}`);
  }
}
function openFull(view='lyrics'){
  const player=$('fs-player');
  if(!player.open){
    fullFocus=document.activeElement;
    player.showModal();
    player.classList.add('open');
  }
  fsView=view;applyFsView();renderQueue();
  $('fs-play').focus();
}
function closeFull(){
  const player=$('fs-player');
  if(!player.open)return;
  player.close();
  player.classList.remove('open');
  if($('toast').parentElement===player)document.body.append($('toast'));
  fullFocus?.focus();
}
function toggleFsView(){fsView=fsView==='lyrics'?'queue':'lyrics';applyFsView();renderQueue()}
function applyFsView(){
  $('fs-lrc').style.display=fsView==='lyrics'?'':'none';
  $('fs-queue').style.display=fsView==='queue'?'':'none';
  $('fs-lrc').dataset.centered='';syncLyric();
}
function toggleQueue(show=$('queue-drawer').hidden){
  $('queue-drawer').hidden=!show;
  $('pb-queue').setAttribute('aria-expanded',show);
  if(show)renderQueue();
}
function removeFromQueue(index){
  if(index===qIndex){
    queue.splice(index,1);
    if(queue.length)playIndex(Math.min(index,queue.length-1));else clearQueue();
    return;
  }
  queue.splice(index,1);
  if(index<qIndex)qIndex--;
  renderQueue();
}
function clearQueue(){
  activePlayback?.controller.abort();
  activePlayback=null;queue=[];qIndex=-1;
  audio.pause();audio.removeAttribute('src');audio.load();
  $('pb-name').textContent='未在播放';$('fs-title').textContent='TuneDav';$('fs-artist').textContent='未在播放';
  $('pb-quality').hidden=true;$('fs-fav').hidden=true;
  for(const id of ['pb-cover','fs-cover','fs-bg'])setCover($(id),'');
  setPlayStatus('');renderQueue();updateProgress();
  lyricLines=[];lyricIdx=-1;renderLyric();
  document.title='TuneDav';
  if('mediaSession' in navigator)navigator.mediaSession.metadata=null;
}
function renderQueue(){
  const rows=queue.map((t,i)=>`<div class="queue-item"><button class="fs-q-row ${i===qIndex?'active':''}" onclick="playIndex(${i})" aria-current="${i===qIndex?'true':'false'}">
    <span class="fs-q-idx">${i+1}</span>${coverMarkup(coverURL(t),'fs-q-cov')}
    <span class="fs-q-meta"><span class="fs-q-name">${esc(t.name)}</span><br><span class="fs-q-artist">${esc(t.artist)}</span></span></button>
    <button class="queue-remove" aria-label="移出队列" onclick="removeFromQueue(${i})">×</button></div>`).join('');
  const content=`<div class="fs-q-head"><span>${queue.length} 首</span>${queue.length?'<button onclick="clearQueue()">清空</button>':''}</div>`+(rows||'<div class="empty">队列为空</div>');
  for(const id of ['queue-list','fs-queue'])$(id).innerHTML=content;
  document.querySelectorAll('tr[data-track]').forEach(el=>el.classList.toggle('playing',qIndex>=0&&el.dataset.track===trackKey(queue[qIndex])));
}
document.addEventListener('keydown',e=>{
  if($('confirm-dialog').open||$('mount-dialog').open)return;
  if(e.key==='Escape'){
    if($('fs-player').open){e.preventDefault();closeFull()}
    else if(!$('queue-drawer').hidden)toggleQueue(false);
    else toggleNav(false);
  }
  if(e.code==='Space'&&me&&!/INPUT|TEXTAREA|SELECT|BUTTON/.test(document.activeElement.tagName)){
    e.preventDefault();togglePlay();
  }
});
$('fs-player').addEventListener('cancel',event=>{event.preventDefault();closeFull()});
window.addEventListener('popstate',restoreRoute);
loadSession().catch(()=>{});
