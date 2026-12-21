(() => {
  const $ = (s) => document.querySelector(s);
  const $$ = (s) => Array.from(document.querySelectorAll(s));
  let printers = [];
  let selectedFile = null;

  const titles = {
    dashboard: ['概览', '打印服务运行状态一览'],
    print: ['立即打印', '上传文件并配置打印参数'],
    printers: ['打印机', '管理 CUPS 中的打印机队列'],
    drivers: ['驱动管理', '按需 apt 安装常用打印机驱动'],
    jobs: ['任务队列', '查看并管理当前打印任务'],
    settings: ['系统与日志', '应用信息与安装记录']
  };

  function toast(msg, err) {
    const t = $('#toast');
    t.textContent = msg;
    t.className = 'toast show' + (err ? ' err' : '');
    clearTimeout(t._timer);
    t._timer = setTimeout(() => (t.className = 'toast'), 3200);
  }
  // 兼容直接访问根路径和 fnOS 网关前缀（/app/cups-print/）
  const APP_BASE = (() => {
    const s = document.currentScript;
    const href = s ? s.src : location.href;
    try { return new URL('.', href).pathname; } catch { return '/'; }
  })();
  function appURL(path) {
    if (/^https?:\/\//i.test(path)) return path;
    return APP_BASE + String(path).replace(/^\//, '');
  }
  async function api(path, opts) {
    const res = await fetch(appURL(path), opts);
    if (res.status === 401) { location.href = appURL('login'); throw new Error('未登录'); }
    let data;
    try { data = await res.json(); } catch { data = { ok: false, error: '响应格式错误' }; }
    if (!res.ok || data.ok === false) throw new Error(data.error || ('请求失败 ' + res.status));
    return data;
  }
  const post = (path, body) => api(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) });
  const del = (path) => api(path, { method: 'DELETE' });

  function goto(page) {
    if (page !== 'drivers' && driverTimer) { clearInterval(driverTimer); driverTimer = null; }
    $$('.nav-item, .m-nav').forEach((b) => b.classList.toggle('active', b.dataset.page === page));
    $$('.page').forEach((p) => p.classList.toggle('hidden', p.id !== 'page-' + page));
    $('#pageTitle').textContent = titles[page][0];
    $('#pageSub').textContent = titles[page][1];
    if (page === 'dashboard') { loadStatus(); loadProgress(); }
    if (page === 'print') { loadPrinters(); loadPrintRecent(); }
    if (page === 'printers') loadPrinters();
    if (page === 'drivers') { loadDrivers(); pollDriverTask(); }
    if (page === 'jobs') loadJobs();
    if (page === 'settings') { loadProgress(); loadLogs(); }
  }

  async function loadStatus() {
    try {
      const d = await api('/api/status');
      $('#sideDot').className = 'dot ' + (d.cupsRunning ? 'ok' : 'bad');
      $('#sideStatus').textContent = d.cupsRunning ? 'CUPS 运行中' : 'CUPS 未运行';
      $('#heroTitle').textContent = d.cupsRunning ? '打印服务运行正常' : 'CUPS 服务未就绪';
      $('#heroDesc').textContent = d.cupsRunning ? ('CUPS ' + (d.cupsVersion || '') + ' · ' + d.cupsMessage) : d.cupsMessage;
      $('#statPrinters').textContent = d.printerCount;
      $('#statJobs').textContent = d.jobCount;
      $('#statToday').textContent = d.todayPrints;
      $('#statVersion').textContent = d.cupsVersion || '2.x';
      $('#infoPort').textContent = location.port || (location.protocol === 'https:' ? '443' : '80');
      $('#infoData').textContent = '应用数据目录（本地文件）';
    } catch (e) { toast(e.message, true); }
  }

  async function loadProgress() {
    try {
      const p = await api('/api/progress');
      const lines = (p.lines || []).slice(-8).join('\n');
      const html = `<strong>${escapeHtml(p.stage || '-')} · ${p.percent || 0}%</strong>
        <div class="bar"><i style="width:${p.percent || 0}%"></i></div>
        <div>${escapeHtml(p.message || '')}</div>
        ${p.error ? '<div style="color:#dc2626;margin-top:6px">' + escapeHtml(p.error) + '</div>' : ''}
        ${lines ? '<pre class="mini-log">' + escapeHtml(lines) + '</pre>' : ''}`;
      $('#dashProgress').innerHTML = html;
      $('#settingsProgress').innerHTML = html;
    } catch (e) { $('#dashProgress').textContent = e.message; }
  }

  async function loadPrinters() {
    try {
      const d = await api('/api/printers');
      printers = d.printers || [];
      const opts = printers.map((p) => `<option value="${attr(p.name)}">${escapeHtml(p.name)}${p.default ? '（默认）' : ''}</option>`).join('');
      $('#optPrinter').innerHTML = opts || '<option value="">暂无打印机</option>';
      $('#printerList').innerHTML = printers.length ? printers.map((p) => `
        <div class="printer-item">
          <div class="pname">▣ ${escapeHtml(p.name)} ${p.default ? '<span class="badge">默认</span>' : ''}</div>
          <div class="puri">${escapeHtml(p.uri || '设备地址未识别，不影响打印')}</div>
          <div><span class="badge ${p.enabled ? '' : 'red'}">${escapeHtml(p.state)}</span>
          <span class="badge gray">${p.accepting ? '接受任务' : '拒绝任务'}</span>
          <span class="badge gray">${p.jobs || 0} 个任务</span></div>
          <div class="row-btns">
            ${p.default ? '' : `<button class="btn small" data-default="${attr(p.name)}">默认</button>`}
            <button class="btn small" data-test="${attr(p.name)}">测试</button>
            <button class="btn small" data-supplies="${attr(p.name)}">墨量</button>
            <button class="btn small danger" data-remove="${attr(p.name)}">删除</button>
          </div>
        </div>`).join('') : '<div class="empty">还没有打印机，点击右上角添加。</div>';
    } catch (e) { toast(e.message, true); }
  }

  let driverTimer = null;
  async function loadDrivers() {
    try {
      const d = await api('/api/drivers');
      const list = d.drivers || [];
      $('#driverList').innerHTML = list.map((x) => `
        <div class="printer-item">
          <div class="pname">⬡ ${escapeHtml(x.name)} ${x.installed ? '<span class="badge">已安装</span>' : ''}</div>
          <div class="puri">${escapeHtml(x.desc)}<br><code>${escapeHtml(x.package)}</code></div>
          ${x.installed ? '<span class="installed-label">✓ 已安装</span>' : `<button class="btn small primary" data-driver="${attr(x.package)}">安装驱动</button>`}
        </div>`).join('');
    } catch (e) { toast(e.message, true); }
  }

  async function pollDriverTask() {
    if (driverTimer) { clearInterval(driverTimer); driverTimer = null; }
    const tick = async () => {
      if ($('.nav-item.active')?.dataset.page !== 'drivers') return;
      try {
        const d = await api('/api/drivers/task');
        const t = d.task;
        if (!t) { $('#driverProgress').textContent = '暂无安装任务'; $('#driverTaskName').textContent = '空闲'; return; }
        $('#driverTaskName').textContent = t.name || '';
        const lines = (t.lines || []).slice(-6).join('\n');
        $('#driverProgress').innerHTML = `<strong>${escapeHtml(t.stage || '')} · ${t.percent || 0}%</strong>
          <div class="bar"><i style="width:${t.percent || 0}%"></i></div>
          <div>${escapeHtml(t.message || '')}</div>
          ${t.error ? '<div style="color:#dc2626;margin-top:6px">' + escapeHtml(t.error) + '</div>' : ''}
          ${lines ? '<pre class="mini-log">' + escapeHtml(lines) + '</pre>' : ''}`;
        if (t.running && !driverTimer) driverTimer = setInterval(tick, 1200);
        if (!t.running && driverTimer) { clearInterval(driverTimer); driverTimer = null; loadDrivers(); }
      } catch (e) { /* 忽略轮询瞬断 */ }
    };
    await tick();
  }

  async function loadJobs() {
    try {
      const d = await api('/api/jobs?filter=' + encodeURIComponent($('#jobFilter').value));
      const jobs = d.jobs || [];
      $('#jobRows').innerHTML = jobs.length ? jobs.map((j) => `<tr>
        <td>${escapeHtml(j.id)}</td><td>${escapeHtml(j.user)}</td><td>${escapeHtml(j.size)}</td>
        <td>${escapeHtml(j.date)}</td><td><span class="badge">${escapeHtml(j.state)}</span></td>
        <td>${j.filter === 'not-completed' ? `<button class="link" data-cancel="${attr(j.id)}">取消</button>` : ''}</td>
      </tr>`).join('') : '<tr><td colspan="6" class="empty">暂无任务</td></tr>';
    } catch (e) { toast(e.message, true); }
  }

  async function showSupplies(name) {
    $('#supplyModal').classList.remove('hidden');
    $('#supplyTitle').textContent = name + ' · 耗材状态';
    $('#supplyBody').innerHTML = '正在通过 IPP 读取…';
    try {
      const d = await api('/api/printers/' + encodeURIComponent(name) + '/supplies');
      if (!d.supported) {
        $('#supplyBody').innerHTML = '<div class="empty">' + escapeHtml(d.message || '该打印机未提供墨量信息') + '</div>';
        return;
      }
      $('#supplyBody').innerHTML = (d.items || []).map((x) => {
        const lv = Math.max(0, Math.min(100, x.level || 0));
        const color = lv <= 15 ? '#dc2626' : lv <= 35 ? '#d97706' : '#0d9488';
        return `<div class="supply-row"><div class="sname">${escapeHtml(x.name)}<br><small class="muted">${escapeHtml(x.type || '')}</small></div>
          <div class="sbar"><i style="width:${lv}%;background:${color}"></i></div>
          <div class="slevel">${lv}%</div></div>`;
      }).join('') + '<p class="hint">数据来源：' + escapeHtml(d.source || 'IPP') + '。部分机型或驱动不提供耗材数据。</p>';
    } catch (e) { $('#supplyBody').innerHTML = '<div class="empty">' + escapeHtml(e.message) + '</div>'; }
  }

  async function loadPrintRecent() {
    try {
      const d = await api('/api/history');
      const rs = (d.records || []).slice(0, 8);
      $('#printRecentRows').innerHTML = rs.length ? rs.map((r) => `<tr>
        <td>${escapeHtml(r.time)}</td><td>${escapeHtml(r.file)}</td><td>${escapeHtml(r.printer)}</td>
        <td>${r.copies}</td><td>${escapeHtml(r.jobID)}</td><td><span class="badge">${escapeHtml(r.status)}</span></td>
        <td>${r.preview ? `<a class="link" href="${attr(appURL(r.preview))}" target="_blank">预览</a>` : '-'}</td>
      </tr>`).join('') : '<tr><td colspan="7" class="empty">暂无打印记录，提交任务后会显示在这里</td></tr>';
    } catch (e) { $('#printRecentRows').innerHTML = '<tr><td colspan="7" class="empty">记录加载失败</td></tr>'; }
  }

  async function loadLogs() {
    try {
      const d = await api('/api/logs');
      $('#logBox').textContent = (d.lines || []).join('\n') || '（暂无日志）';
    } catch (e) { $('#logBox').textContent = e.message; }
  }

  function escapeHtml(s) { return String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }
  function attr(s) { return escapeHtml(s).replace(/`/g, '&#96;'); }

  $$('.nav-item, .m-nav').forEach((b) => b.addEventListener('click', () => goto(b.dataset.page)));
  $$('[data-go]').forEach((b) => b.addEventListener('click', () => goto(b.dataset.go)));
  $('#refreshBtn').addEventListener('click', () => { goto($('.nav-item.active').dataset.page); toast('已刷新'); });
  $('#clock').textContent = new Date().toLocaleString('zh-CN');

  const dz = $('#dropzone'), fi = $('#fileInput');
  dz.addEventListener('click', () => fi.click());
  fi.addEventListener('change', () => { if (fi.files[0]) pickFile(fi.files[0]); });
  ['dragenter', 'dragover'].forEach((e) => dz.addEventListener(e, (ev) => { ev.preventDefault(); dz.classList.add('drag'); }));
  ['dragleave', 'drop'].forEach((e) => dz.addEventListener(e, (ev) => { ev.preventDefault(); dz.classList.remove('drag'); }));
  dz.addEventListener('drop', (ev) => { if (ev.dataTransfer.files[0]) pickFile(ev.dataTransfer.files[0]); });
  function pickFile(f) {
    selectedFile = f;
    nasSelected = null;
    $('#fileChip').classList.remove('hidden');
    $('#fileName').textContent = f.name;
    $('#fileSize').textContent = (f.size / 1024 / 1024).toFixed(2) + ' MB';
  }

  // ---- NAS 文件选择 ----
  let nasSelected = null;
  async function nasBrowse(path) {
    try {
      const d = await api('/api/nas/list' + (path ? '?path=' + encodeURIComponent(path) : ''));
      $('#nasPath').textContent = d.path;
      const rows = (d.entries || []).map((e) => `<button type="button" class="nas-row" data-path="${attr(e.path)}" data-dir="${e.isDir ? '1' : '0'}">
        <span class="nas-ico">${e.isDir ? '📁' : '📄'}</span>
        <span class="nas-name">${attr(e.name)}</span>
        ${e.isDir ? '' : '<small>' + (e.size / 1024 / 1024).toFixed(2) + ' MB</small>'}
      </button>`).join('');
      const up = d.parent ? `<button type="button" class="nas-row" data-path="${attr(d.parent)}" data-dir="1"><span class="nas-ico">↰</span><span class="nas-name">返回上一级</span></button>` : '';
      $('#nasList').innerHTML = up + (rows || '<div class="empty">此目录没有可打印的文件</div>');
    } catch (e) { $('#nasList').innerHTML = '<div class="empty">' + escapeHtml(e.message) + '</div>'; }
  }
  $('#nasPickBtn').addEventListener('click', () => { $('#nasModal').classList.remove('hidden'); nasBrowse(''); });
  $('#nasClose').addEventListener('click', () => $('#nasModal').classList.add('hidden'));
  $('#nasModal').addEventListener('click', (ev) => { if (ev.target === $('#nasModal')) $('#nasModal').classList.add('hidden'); });
  $('#nasList').addEventListener('click', (ev) => {
    const row = ev.target.closest('.nas-row');
    if (!row) return;
    if (row.dataset.dir === '1') { nasBrowse(row.dataset.path); return; }
    const name = row.querySelector('.nas-name').textContent;
    nasSelected = { path: row.dataset.path, name };
    selectedFile = null;
    $('#fileChip').classList.remove('hidden');
    $('#fileName').textContent = name;
    $('#fileSize').textContent = 'NAS 文件';
    $('#nasModal').classList.add('hidden');
    toast('已选择 NAS 文件，请提交打印');
  });

  $('#submitPrint').addEventListener('click', async () => {
    if (!selectedFile && !nasSelected) return toast('请先选择文件', true);
    const printer = $('#optPrinter').value;
    if (!printer) return toast('没有可用打印机', true);
    const btn = $('#submitPrint'); btn.disabled = true; btn.textContent = '正在提交…';
    try {
      let d;
      if (nasSelected) {
        d = await api('/api/print-nas', {
          method: 'POST', headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            path: nasSelected.path, printer,
            copies: parseInt($('#optCopies').value, 10) || 1,
            media: $('#optMedia').value, sides: $('#optSides').value,
            color: $('#optColor').value, orientation: $('#optOrientation').value,
            pageRanges: $('#optRanges').value, fitToPage: $('#optFit').checked,
          }),
        });
      } else {
        const fd = new FormData();
        fd.append('file', selectedFile);
        const fields = { printer, copies: $('#optCopies').value, media: $('#optMedia').value,
          sides: $('#optSides').value, color: $('#optColor').value,
          orientation: $('#optOrientation').value, pageRanges: $('#optRanges').value,
          fitToPage: $('#optFit').checked ? '1' : '0' };
        Object.entries(fields).forEach(([k, v]) => fd.append(k, v));
        d = await api('/api/print', { method: 'POST', body: fd });
      }
      toast('已提交：' + d.jobID);
      $('#printHint').innerHTML = `任务 <b>${escapeHtml(d.jobID)}</b> 已发送到 CUPS。可在「任务队列」查看状态。`;
      loadPrintRecent();
      if (d.record && d.record.preview) {
        $('#previewCard').classList.remove('hidden');
        $('#previewFrame').src = appURL(d.record.preview);
      }
    } catch (e) { toast(e.message, true); $('#printHint').textContent = e.message; }
    btn.disabled = false; btn.textContent = '提交打印任务';
  });
  $('#closePreview').addEventListener('click', () => $('#previewCard').classList.add('hidden'));

  $('#addPrinterBtn').addEventListener('click', () => $('#addPrinterForm').classList.toggle('hidden'));
  $('#cancelPrinter').addEventListener('click', () => $('#addPrinterForm').classList.add('hidden'));
  $('#discoverPrinters').addEventListener('click', async (ev) => {
    const btn = ev.currentTarget;
    const box = $('#discoverResults');
    btn.disabled = true; btn.textContent = '扫描中…';
    box.classList.remove('hidden');
    box.innerHTML = '<div class="discover-empty">正在扫描网络打印机…</div>';
    try {
      const subnet = $('#discoverSubnet').value.trim();
      const d = await api('/api/printers/discover' + (subnet ? '?subnet=' + encodeURIComponent(subnet) : ''));
      const devices = d.devices || [];
      if (!devices.length) {
        box.innerHTML = '<div class="discover-empty">' + escapeHtml(d.message || '未发现可添加的打印机，请手动填写 URI。') + '</div>';
        return;
      }
      box.innerHTML = devices.map((x) => `<button type="button" class="discover-item" data-uri="${attr(x.uri)}" data-name="${attr(x.suggestedName || x.name)}" data-model="${attr(x.driverModel || '')}"><strong>${attr(x.suggestedName || x.name)}</strong><span>${attr(x.source)} · ${attr(x.uri)}</span></button>`).join('');
    } catch (e) {
      toast(e.message, true);
      box.innerHTML = '<div class="discover-empty">' + escapeHtml(e.message) + '</div>';
    } finally {
      btn.disabled = false; btn.textContent = '自动发现';
    }
  });
  $('#discoverResults').addEventListener('click', (ev) => {
    const item = ev.target.closest('.discover-item');
    if (!item) return;
    $('#newURI').value = item.dataset.uri;
    if (!$('#newName').value.trim()) $('#newName').value = item.dataset.name;
    if (item.dataset.model) $('#newModel').value = item.dataset.model;
    autoProbePrinter();
    toast('已填入发现的设备，请确认后添加');
  });
  let probeSeq = 0;
  async function autoProbePrinter() {
    const uri = $('#newURI').value.trim();
    if (!/^ipps?:\/\//i.test(uri)) return;
    const seq = ++probeSeq;
    try {
      const d = await api('/api/printers/probe?uri=' + encodeURIComponent(uri));
      if (seq !== probeSeq) return;
      if (d.suggestedName) $('#newName').value = d.suggestedName;
      if (d.driverModel) $('#newModel').value = d.driverModel;
    } catch (e) { /* 探测失败时保留用户已填内容 */ }
  }
  $('#newURI').addEventListener('change', autoProbePrinter);
  $('#savePrinter').addEventListener('click', async () => {
    try {
      await post('/api/printers', { name: $('#newName').value.trim(), uri: $('#newURI').value.trim(), model: $('#newModel').value.trim() });
      toast('打印机已添加'); $('#addPrinterForm').classList.add('hidden'); loadPrinters();
    } catch (e) { toast(e.message, true); }
  });
  $('#printerList').addEventListener('click', async (ev) => {
    const d = ev.target.dataset;
    try {
      if (d.default) { await post('/api/printers/' + encodeURIComponent(d.default) + '/default'); toast('已设为默认'); }
      if (d.test) { const r = await post('/api/printers/' + encodeURIComponent(d.test) + '/test'); toast('测试页已提交：' + r.jobID); }
      if (d.supplies) { showSupplies(d.supplies); return; }
      if (d.remove && confirm('确定删除打印机 ' + d.remove + '？')) { await del('/api/printers/' + encodeURIComponent(d.remove)); toast('已删除'); }
      if (d.default || d.test || d.remove) loadPrinters();
    } catch (e) { toast(e.message, true); }
  });
  $('#driverList').addEventListener('click', async (ev) => {
    const pkg = ev.target.dataset.driver;
    if (!pkg) return;
    try {
      await post('/api/drivers/install', { package: pkg });
      toast('驱动安装已开始');
      pollDriverTask();
    } catch (e) { toast(e.message, true); }
  });
  let driverFile = null;
  const ddz = $('#driverDropzone'), dfi = $('#driverFileInput');
  ddz.addEventListener('click', () => dfi.click());
  dfi.addEventListener('change', () => { if (dfi.files[0]) pickDriverFile(dfi.files[0]); });
  ['dragenter', 'dragover'].forEach((e) => ddz.addEventListener(e, (ev) => { ev.preventDefault(); ddz.classList.add('drag'); }));
  ['dragleave', 'drop'].forEach((e) => ddz.addEventListener(e, (ev) => { ev.preventDefault(); ddz.classList.remove('drag'); }));
  ddz.addEventListener('drop', (ev) => { if (ev.dataTransfer.files[0]) pickDriverFile(ev.dataTransfer.files[0]); });
  function pickDriverFile(f) {
    driverFile = f;
    $('#driverFileChip').classList.remove('hidden');
    $('#driverFileName').textContent = f.name;
    $('#driverFileSize').textContent = (f.size / 1024 / 1024).toFixed(2) + ' MB';
  }
  $('#uploadDriverBtn').addEventListener('click', async () => {
    if (!driverFile) return toast('请先选择驱动文件', true);
    const ext = driverFile.name.toLowerCase().split('.').pop();
    if (!['ppd', 'gz', 'deb', 'zip'].includes(ext)) return toast('只支持 .ppd / .ppd.gz / .deb / .zip', true);
    const fd = new FormData();
    fd.append('file', driverFile);
    const btn = $('#uploadDriverBtn'); btn.disabled = true; btn.textContent = '正在上传…';
    try {
      await api('/api/drivers/upload', { method: 'POST', body: fd });
      toast('驱动上传成功，正在安装');
      $('#driverUploadHint').textContent = '文件已上传，安装进度见下方。';
      pollDriverTask();
    } catch (e) { toast(e.message, true); $('#driverUploadHint').textContent = e.message; }
    btn.disabled = false; btn.textContent = '上传并安装';
  });
  $('#jobFilter').addEventListener('change', loadJobs);
  $('#closeSupply').addEventListener('click', () => $('#supplyModal').classList.add('hidden'));
  $('#supplyModal').addEventListener('click', (ev) => { if (ev.target.id === 'supplyModal') $('#supplyModal').classList.add('hidden'); });
  $('#jobRows').addEventListener('click', async (ev) => {
    const id = ev.target.dataset.cancel;
    if (!id) return;
    try { await del('/api/jobs/' + encodeURIComponent(id)); toast('任务已取消'); loadJobs(); }
    catch (e) { toast(e.message, true); }
  });
  $('#refreshPrintRecent').addEventListener('click', loadPrintRecent);
  $('#clearPrintRecent').addEventListener('click', async () => {
    if (!confirm('确定清空全部打印记录吗？对应的上传文件和预览文件也会一并删除。')) return;
    try {
      await api('/api/history', { method: 'DELETE' });
      toast('已清空打印记录与上传文件');
      loadPrintRecent();
    } catch (e) { toast(e.message); }
  });
  $('#refreshLogs').addEventListener('click', loadLogs);

  // 密码鉴权：未启用时隐藏退出按钮与修改密码卡片
  api('/api/auth').then((d) => {
    if (!d.required) {
      $('#logoutBtn').classList.add('hidden');
      $('#changePwCard').classList.add('hidden');
      $('#infoAuth').textContent = '未启用（安装时未设置密码）';
    }
  }).catch(() => {});
  $('#logoutBtn').addEventListener('click', async () => {
    try { await post('/api/logout'); } catch {}
    location.href = appURL('login');
  });
  $('#changePwBtn').addEventListener('click', async () => {
    const oldP = $('#pwOld').value, n1 = $('#pwNew').value, n2 = $('#pwNew2').value;
    if (!oldP || !n1) return toast('请填写原密码与新密码', true);
    if (n1 !== n2) return toast('两次输入的新密码不一致', true);
    if (n1.length < 6) return toast('新密码至少 6 位', true);
    const btn = $('#changePwBtn'); btn.disabled = true; btn.textContent = '提交中…';
    try {
      await post('/api/password', { oldPassword: oldP, newPassword: n1 });
      toast('密码已修改');
      $('#pwOld').value = $('#pwNew').value = $('#pwNew2').value = '';
    } catch (e) { toast(e.message, true); }
    btn.disabled = false; btn.textContent = '修改密码';
  });

  goto('dashboard');
})();
