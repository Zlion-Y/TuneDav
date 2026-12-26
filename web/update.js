let programUpdate = null;
let programUpdateBusy = false;

function updateMessage(message, error = false) {
  const status = $('update-status');
  status.textContent = message;
  status.classList.toggle('is-error', error);
}

function displayProgramUpdate(data) {
  programUpdate = data;
  $('update-version').textContent = `${data.version} · ${data.platform}`;
  $('update-check').disabled = programUpdateBusy || !data.repo;
  $('update-online').hidden = !data.enabled || !data.available;
  $('update-online').disabled = programUpdateBusy;
  $('update-upload').disabled = programUpdateBusy || !data.enabled;
  $('update-file').disabled = programUpdateBusy || !data.enabled;
}

async function loadProgramVersion() {
  if(programUpdateBusy) return;
  try {
    const data = await api('/api/update');
    displayProgramUpdate(data);
    if(!data.enabled) updateMessage('自更新需要 Linux 和已配置的签名公钥。');
  } catch(error) { updateMessage(error.message, true); }
}

async function checkProgramUpdate() {
  if(programUpdateBusy) return;
  $('update-check').disabled = true;
  $('update-online').hidden = true;
  updateMessage('正在检查 GitHub Releases…');
  try {
    const data = await api('/api/update?check=1');
    displayProgramUpdate(data);
    updateMessage(data.available ? `发现新版 ${data.latest}` : `当前已是最新版本 ${data.version}`);
  } catch(error) {
    $('update-check').disabled = false;
    updateMessage(error.message, true);
  }
}

async function installProgramUpdate(source) {
  if(programUpdateBusy || !programUpdate?.enabled) return;
  const file = $('update-file').files[0];
  const target = source === 'upload' ? file?.name : programUpdate.latest;
  if(!target || !await confirmAction(`安装 ${target} 后，TuneDav 会重启。正在进行的播放和共享连接会短暂断开。`, '安装并重启')) return;
  programUpdateBusy = true;
  displayProgramUpdate(programUpdate);
  updateMessage(source === 'upload' ? '正在上传并校验签名…' : '正在下载并校验签名…');
  try {
    const response = await api(`/api/update/${source}`, source === 'upload' ? {
      method:'POST', headers:{'Content-Type':'application/octet-stream'}, body:file
    } : {method:'POST', body:JSON.stringify({version:target})});
    updateMessage(`已安装 ${response.version}，等待服务重启…`);
    for(let attempt=0; attempt<20; attempt++) {
      await new Promise(resolve=>setTimeout(resolve,1500));
      try {
        const status = await api('/api/update',{signal:AbortSignal.timeout(3000)});
        if(status.version===response.version) { location.reload();return }
      } catch {}
    }
    updateMessage('新版已写入，请确认服务已重启后刷新页面。', true);
  } catch(error) { updateMessage(error.message, true); }
  finally { programUpdateBusy=false;displayProgramUpdate(programUpdate); }
}
