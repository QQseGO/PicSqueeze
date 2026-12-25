((() => {
  'use strict';

  const token = new URLSearchParams(location.search).get('t') || '';
  const $ = (id) => document.getElementById(id);
  const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));
  const ZOOM_MIN = 10;
  const ZOOM_MAX = 400;
  const QUALITY_MIN = 15;
  const QUALITY_MAX = 95;

  const ID_LIST = [
    'appShell', 'aboutBtn', 'dropZone', 'addFilesTop', 'addFolderTop',
    'statCount', 'statCountFoot', 'statOriginal', 'statOriginalFoot', 'statSaved', 'statSavedFoot', 'statSpeed', 'statSpeedFoot',
    'completionBanner', 'completionTitle', 'completionText', 'completionPreviewBtn',
    'queueCount', 'queueSubtitle', 'addMoreBtn', 'clearBtn', 'emptyState', 'emptyAddFiles', 'emptyAddFolder', 'taskList',
    'actionBar', 'progressText', 'progressPercent', 'progressTrack', 'progressFill', 'progressDetail', 'progressOutputDir',
    'startBtn', 'startBtnLabel', 'cancelBtn', 'openOutputDirBtn',
    'qualityRange', 'qualityValue', 'qualityHelp', 'pngModeTag', 'pngModeGroup', 'pngHelp', 'pngToJpegToggle', 'pngEngineLine', 'outputDirBtn', 'outputDirText', 'engineThreads',
    'jpegEngineLine', 'gpuStatusText',
    'dropOverlay', 'dropTitle', 'dropSub', 'toastRoot',
    'previewModal', 'previewFormat', 'previewTitle', 'previewPath', 'previewCloseBtn', 'viewModeGroup',
    'liveParamsBar', 'previewQualityRange', 'previewQualityValue', 'previewPngToJpegWrap', 'previewPngToJpeg',
    'zoomOutBtn', 'zoomRange', 'zoomInBtn', 'zoomLabel', 'zoomFitBtn', 'previewMeta',
    'metaOriginal', 'metaOutput', 'metaPixels', 'metaSaved', 'metaNote', 'previewStage',
    'beforePane', 'beforeViewport', 'beforeSize', 'beforeImg', 'afterPane', 'afterViewport', 'afterSize', 'afterImg',
    'afterPlaceholder', 'afterSaving', 'previewHint', 'previewOpenFolderBtn', 'previewDoneBtn',
    'aboutModal', 'aboutVersion', 'aboutCloseBtn', 'aboutSpeed'
  ];
  const dom = {};
  for (const id of ID_LIST) dom[id] = $(id);
  dom.afterPlaceholderTitle = dom.afterPlaceholder.querySelector('strong');
  dom.afterPlaceholderText = dom.afterPlaceholder.querySelector('span:last-child');
  dom.beforeCanvas = dom.beforeViewport.querySelector('.image-canvas');
  dom.afterCanvas = dom.afterViewport.querySelector('.image-canvas');
  dom.beforeCanvasImg = dom.beforeViewport.querySelector('img');
  dom.afterCanvasImg = dom.afterViewport.querySelector('img');

  const ui = {
    boot: null,
    state: null,
    settings: { quality: 82, pngMode: 'balanced', pngToJpeg: true },
    actionLock: false,
    uploading: false,
    ready: false,
    rows: new Map(),
    lastNotifiedRun: 0,
    banner: null,
    preview: {
      id: null, viewMode: 'compare', fitMode: true, zoom: 100, lastFocus: null, fitBefore: 0, fitAfter: 0,
      refW: 0, refH: 0, drag: null, syncLock: null,
      liveTimer: null, liveCtrl: null, liveSeq: 0, liveKey: '', liveBlobUrl: '', liveData: null, liveErr: '', liveLoading: false
    },
    aboutOpen: false,
    pollTimer: null,
    polling: false,
    dragDepth: 0,
    toastTimers: new Map(),
    uploadStatus: null
  };

  // ---------- small formatting helpers ----------
  function formatBytes(bytes) {
    if (!Number.isFinite(bytes)) return '—';
    const sign = bytes < 0 ? '−' : '';
    let n = Math.abs(bytes);
    if (n < 1024) return `${sign}${Math.round(n)} B`;
    const units = ['KB', 'MB', 'GB', 'TB'];
    let u = -1;
    do { n /= 1024; u += 1; } while (n >= 1024 && u < units.length - 1);
    const digits = n >= 100 ? 0 : n >= 10 ? 1 : 2;
    const text = n.toFixed(digits).replace(/\.0+$/, '');
    return `${sign}${text} ${units[u]}`;
  }

  function formatDuration(ms) {
    if (!Number.isFinite(ms) || ms <= 0) return '0 ms';
    if (ms < 1000) return `${Math.max(1, Math.round(ms))} ms`;
    if (ms < 60000) {
      const s = ms / 1000;
      return `${s.toFixed(s < 10 ? 2 : 1).replace(/\.0+$/, '')} 秒`;
    }
    const minutes = Math.floor(ms / 60000);
    const seconds = Math.round((ms % 60000) / 1000);
    return `${minutes} 分 ${seconds} 秒`;
  }

  function formatRate(mbps) {
    if (!Number.isFinite(mbps) || mbps <= 0) return '—';
    if (mbps >= 1000) return `${(mbps / 1000).toFixed(mbps >= 10000 ? 1 : 2)} GB/s`;
    return `${mbps >= 100 ? Math.round(mbps) : mbps.toFixed(1)} MB/s`;
  }

  function formatPercent(v) {
    if (!Number.isFinite(v)) return '0%';
    if (Math.abs(v) < 0.05) return '0%';
    return `${v.toFixed(1).replace(/\.0$/, '')}%`;
  }

  function errorText(err) {
    if (!err) return '未知错误';
    if (typeof err === 'string') return err;
    return err.message || String(err);
  }

  function apiUrl(path, params = {}) {
    const url = new URL(path, location.origin);
    for (const [key, value] of Object.entries(params)) {
      if (value !== undefined && value !== null && value !== '') url.searchParams.set(key, String(value));
    }
    if (token) url.searchParams.set('t', token);
    return url.pathname + url.search;
  }

  function setText(node, text) {
    if (node && node.textContent !== text) node.textContent = text;
  }

  // ---------- toasts ----------
  const TOAST_GLYPH = { info: 'i', success: '✓', warn: '!', error: '!' };

  function dismissAllToasts(exceptId) {
    for (const node of Array.from(dom.toastRoot.children)) {
      if (exceptId && node.id === exceptId) continue;
      const timer = ui.toastTimers.get(node.id);
      if (timer) clearTimeout(timer);
      ui.toastTimers.delete(node.id);
      node.remove();
    }
  }

  function dismissToast(id) {
    const node = document.getElementById(id);
    const timer = ui.toastTimers.get(id);
    if (timer) { clearTimeout(timer); ui.toastTimers.delete(id); }
    if (!node || node.classList.contains('leaving')) return;
    node.classList.add('leaving');
    setTimeout(() => node.remove(), 190);
  }

  function showToast(message, kind = 'info', opts = {}) {
    const id = opts.id || `toast-${Date.now()}-${Math.random().toString(16).slice(2)}`;
    const safeKind = TOAST_GLYPH[kind] ? kind : 'info';
    let node = document.getElementById(id);
    if (node) {
      clearTimeout(ui.toastTimers.get(id));
      node.className = `toast ${safeKind}`;
      node.querySelector('.toast-icon').textContent = TOAST_GLYPH[safeKind];
      node.querySelector('.toast-message').textContent = message;
    } else {
      node = document.createElement('div');
      node.id = id;
      node.className = `toast ${safeKind}`;
      const icon = document.createElement('span');
      icon.className = 'toast-icon';
      icon.textContent = TOAST_GLYPH[safeKind];
      const msg = document.createElement('div');
      msg.className = 'toast-message';
      msg.textContent = message;
      const close = document.createElement('button');
      close.type = 'button';
      close.className = 'toast-close';
      close.setAttribute('aria-label', '关闭通知');
      close.textContent = '×';
      close.addEventListener('click', () => dismissToast(id));
      node.append(icon, msg, close);
      dom.toastRoot.appendChild(node);
    }
    ui.toastTimers.delete(id);
    const duration = opts.duration !== undefined ? opts.duration : (safeKind === 'error' ? 7000 : safeKind === 'warn' ? 5200 : 3800);
    if (duration > 0) {
      ui.toastTimers.set(id, setTimeout(() => dismissToast(id), duration));
    }
    return id;
  }

  // ---------- action lock + interactivity ----------
  function updateInteractivity() {
    const st = ui.state;
    const busy = !!(st && st.busy);
    const lock = ui.actionLock || ui.uploading;
    const blocked = busy || lock;

    for (const node of [dom.addFilesTop, dom.addFolderTop, dom.emptyAddFiles, dom.emptyAddFolder, dom.addMoreBtn, dom.clearBtn, dom.outputDirBtn, dom.qualityRange, dom.pngToJpegToggle, dom.previewQualityRange, dom.previewPngToJpeg, dom.startBtn, dom.completionPreviewBtn]) {
      if (node) node.disabled = blocked;
    }
    for (const btn of dom.pngModeGroup.querySelectorAll('.seg-btn')) btn.disabled = blocked;

    dom.cancelBtn.disabled = !busy || !!(st && st.cancelRequested);
    setText(dom.cancelBtn, st && st.cancelRequested ? '正在取消…' : '取消');
    dom.startBtn.classList.toggle('is-busy', busy);
    for (const row of ui.rows.values()) {
      row.el.classList.toggle('is-busy', busy || ui.actionLock);
      if (row.remove) row.remove.disabled = busy || ui.actionLock || ui.uploading;
    }
    if (!dom.previewModal.hidden) {
      const task = currentTask();
      dom.previewOpenFolderBtn.disabled = !(task && task.status === 'done' && task.outputPath);
    }
  }

  async function runAction(fn) {
    if (!ui.ready) {
      showToast('界面正在初始化，请稍候…', 'info', { duration: 2400 });
      return;
    }
    if (ui.actionLock) return;
    ui.actionLock = true;
    updateInteractivity();
    try {
      await fn();
    } catch (err) {
      showToast(errorText(err), 'error');
    } finally {
      ui.actionLock = false;
      updateInteractivity();
      await refreshStateSafe();
    }
  }

  // ---------- settings ----------
  function pngModeLabel(mode) {
    return mode === 'fast' ? '极速' : mode === 'max' ? '最小体积' : '均衡';
  }

  function updateSettingsSummary() {
    const q = ui.settings.quality;
    dom.qualityValue.textContent = String(q);
    const fill = ((q - QUALITY_MIN) / (QUALITY_MAX - QUALITY_MIN)) * 100;
    dom.qualityRange.style.setProperty('--fill', `${fill}%`);
    if (dom.previewQualityRange) {
      dom.previewQualityRange.value = String(q);
      dom.previewQualityRange.style.setProperty('--fill', `${fill}%`);
    }
    setText(dom.previewQualityValue, String(q));
    if (q >= 90) {
      dom.qualityHelp.textContent = '高质量：启用 4:4:4 色彩采样，适合文字、产品图或需要保留边缘色彩的图片。';
    } else if (q >= 75) {
      dom.qualityHelp.textContent = '画质与体积的平衡点。默认 82；90 及以上会自动启用 4:4:4 色彩采样。';
    } else if (q >= 40) {
      dom.qualityHelp.textContent = '更小体积：采用 4:2:0 色彩采样，细节会有所取舍；建议压缩后用对比预览检查。';
    } else {
      dom.qualityHelp.textContent = '极限压缩：体积大幅减小，但会出现明显块状失真；建议先用实时预览确认画质。';
    }

    const mode = ui.settings.pngMode;
    for (const btn of dom.pngModeGroup.querySelectorAll('.seg-btn')) {
      const active = btn.dataset.mode === mode;
      btn.classList.toggle('active', active);
      btn.setAttribute('aria-checked', active ? 'true' : 'false');
    }
    const pngText = {
      fast: '极速：zlib 3 · 编码更快，文件略大。',
      balanced: '均衡：zlib 6 · 速度与体积兼顾，推荐日常使用。',
      max: '最小体积：zlib 9 · 输出更小，但 PNG 编码会明显变慢。'
    };
    const convert = !!ui.settings.pngToJpeg;
    if (dom.pngToJpegToggle) dom.pngToJpegToggle.checked = convert;
    if (dom.previewPngToJpeg) dom.previewPngToJpeg.checked = convert;
    setText(dom.pngModeTag, convert ? '无损 + 照片转 JPG' : '始终无损');
    setText(dom.pngEngineLine, convert ? 'PNG：无损编码 · 照片可转 JPG' : 'PNG：无损编码 · CPU');
    dom.pngHelp.textContent = (pngText[mode] || pngText.balanced) + (convert ? ' 透明图/截图保持无损。' : ' 仍然无损。');
    dom.engineThreads.textContent = ui.boot ? `${ui.boot.workers} 路并行 · 最大 ${ui.boot.maxTasks} 张/批` : '正在检测 CPU…';
  }

  function setQuality(value) {
    ui.settings.quality = clamp(Math.round(Number(value) || 82), QUALITY_MIN, QUALITY_MAX);
    dom.qualityRange.value = String(ui.settings.quality);
    updateSettingsSummary();
  }

  function setPngMode(mode) {
    if (!['fast', 'balanced', 'max'].includes(mode)) return;
    ui.settings.pngMode = mode;
    updateSettingsSummary();
  }

  function applyBootstrapControls() {
    const b = ui.boot;
    dom.qualityRange.value = String(ui.settings.quality);
    updateSettingsSummary();
    dom.aboutVersion.textContent = `版本 ${b.version}`;
    if (b.memoryGB > 0) {
      dom.engineThreads.textContent = `${b.workers} 路并行 · ${Math.round(b.memoryGB)} GB 内存`;
    }
    dom.outputDirText.textContent = (b.state && b.state.outputDir) || '未选择';
    dom.outputDirText.title = (b.state && b.state.outputDir) || '';

    const gpu = b.gpu || { active: 'cpu', summary: '' };
    if (gpu.active === 'nvidia') {
      dom.jpegEngineLine.textContent = 'JPG：NVIDIA NVJPEG（GPU 加速）';
      dom.gpuStatusText.textContent = 'NVIDIA NVJPEG 已启用 · 失败或繁忙时自动回退 CPU';
    } else if (gpu.active === 'intel') {
      dom.jpegEngineLine.textContent = 'JPG：Intel Quick Sync 编码（oneVPL）';
      dom.gpuStatusText.textContent = 'Intel oneVPL 编码已启用 · 解码与失败回退走 CPU';
    } else {
      dom.jpegEngineLine.textContent = 'JPG：TurboJPEG SIMD（CPU）';
      dom.gpuStatusText.textContent = '未检测到可用 GPU 加速 · 使用 CPU';
    }
    const gpuLine = dom.gpuStatusText.parentElement;
    if (gpuLine) gpuLine.classList.toggle('active', gpu.active === 'nvidia' || gpu.active === 'intel');
  }

  // ---------- output dir ----------
  function updateOutputDir(text) {
    setText(dom.outputDirText, text || '未选择');
    dom.outputDirText.title = text || '';
    setText(dom.progressOutputDir, text || '—');
  }

  // ---------- state polling ----------
  async function refreshState() {
    if (typeof window.psState !== 'function') throw new Error('界面桥接尚未就绪');
    const st = await window.psState();
    applyState(st);
  }

  async function refreshStateSafe() {
    try { await refreshState(); } catch (err) { /* a transient poll failure must not spam toasts */ }
  }

  function schedulePoll(delay) {
    if (ui.pollTimer) clearTimeout(ui.pollTimer);
    ui.pollTimer = setTimeout(poll, delay);
  }

  async function poll() {
    if (ui.polling) { schedulePoll(140); return; }
    ui.polling = true;
    try { await refreshState(); } catch (err) { /* ignore; surface only on explicit action */ }
    ui.polling = false;
    schedulePoll(ui.state && ui.state.busy ? 180 : 900);
  }

  function applyState(st) {
    ui.state = st;
    updateOutputDir(st.outputDir);
    if (st.busy) hideBanner();
    renderStats(st);
    renderQueue(st);
    renderActionBar(st);
    updateInteractivity();
    if (!dom.previewModal.hidden) refreshPreviewFromState();
    if (st.finishedRunId > ui.lastNotifiedRun) {
      ui.lastNotifiedRun = st.finishedRunId;
      handleRunFinished(st);
    }
  }

  // ---------- stats ----------
  function renderStats(st) {
    const s = st.summary;
    const hasTasks = s.total > 0;
    let jpg = 0, png = 0, heic = 0;
    for (const t of st.tasks) {
      if (t.format === 'png') png += 1;
      else if (t.format === 'heic') heic += 1;
      else jpg += 1;
    }

    setText(dom.statCount, String(s.total));
    if (!hasTasks) setText(dom.statCountFoot, '等待添加图片');
    else if (st.busy) setText(dom.statCountFoot, `正在处理 ${st.runFinished} / ${st.runTotal}`);
    else if (s.failed > 0) setText(dom.statCountFoot, `已完成 ${s.done} 张 · ${s.failed} 张未处理`);
    else if (s.cancelled > 0) setText(dom.statCountFoot, `已完成 ${s.done} 张 · ${s.cancelled} 张已取消`);
    else setText(dom.statCountFoot, `已处理 ${s.done} 张`);

    setText(dom.statOriginal, hasTasks ? formatBytes(s.totalBytes) : '—');
    setText(dom.statOriginalFoot, hasTasks ? (heic > 0 ? `JPG ${jpg} · PNG ${png} · HEIC ${heic}` : `JPG ${jpg} 张 · PNG ${png} 张`) : 'JPG + PNG + HEIC 合计');

    if (s.done > 0) {
      setText(dom.statSaved, formatBytes(Math.max(0, s.savedBytes)));
      let savedFoot = `${formatPercent(s.savedPercent)} · 相对已压缩原图`;
      if (s.keptOriginal > 0) savedFoot = `${formatPercent(s.savedPercent)} · ${s.keptOriginal} 张保留原图`;
      setText(dom.statSavedFoot, savedFoot);
    } else {
      setText(dom.statSaved, '—');
      setText(dom.statSavedFoot, st.busy ? '正在计算…' : '压缩完成后显示');
    }

    if (s.done > 0 && st.throughputMBps > 0) {
      setText(dom.statSpeed, formatRate(st.throughputMBps));
      setText(dom.statSpeedFoot, `${formatDuration(st.elapsedMs)} · ${st.busy ? '实时' : '本轮'}吞吐`);
    } else {
      setText(dom.statSpeed, '—');
      setText(dom.statSpeedFoot, st.busy ? '正在计算…' : '按原图大小 / 实际耗时');
    }
  }

  // ---------- queue rows ----------
  const REMOVE_ICON = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="m7 7 10 10M17 7 7 17" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"/></svg>';

  function statusLabel(task) {
    switch (task.status) {
      case 'running': return task.stage || '压缩中';
      case 'done': return task.keptOriginal ? '保留原图' : '已压缩';
      case 'error': return '未处理';
      case 'cancelled': return '已取消';
      default: return '等待中';
    }
  }

  function isConvertedToJpeg(task) {
    return task.status === 'done' && task.outputFormat && task.outputFormat !== task.format;
  }

  function convertedBadgeLabel(srcFmt, outFmt, compact = false) {
    if (!srcFmt || !outFmt || srcFmt === outFmt) return (srcFmt || '').toUpperCase();
    return compact ? `${srcFmt.toUpperCase()}→${outFmt.toUpperCase()}` : `${srcFmt.toUpperCase()} → ${outFmt.toUpperCase()}`;
  }

  function subParts(task) {
    if (task.error) return task.error;
    const parts = [];
    if (task.width > 0 && task.height > 0) parts.push(`${task.width} × ${task.height}`);
    if (isConvertedToJpeg(task)) parts.push(task.format === 'heic' ? '已转为 JPG' : '已智能转为 JPG');
    if (task.relDir) parts.push(task.relDir);
    if (!parts.length) parts.push(task.format === 'png' ? '无损重编码' : task.format === 'heic' ? '转为 JPG（WIC 解码）' : '智能重编码');
    return parts.join(' · ');
  }

  function taskSig(task) {
    return [task.name, task.format, task.outputFormat || '', task.size, task.status, task.stage || '', task.error || '', task.outputPath || '', task.width || 0, task.height || 0, task.outputSize || 0, task.keptOriginal ? 1 : 0, task.version || 0, task.relDir || '', task.completedRun || 0].join('|');
  }

  function createRow(task) {
    const el = document.createElement('div');
    el.className = 'task-row';
    el.dataset.id = task.id;
    el.tabIndex = 0;
    el.setAttribute('role', 'listitem');
    el.innerHTML = [
      '<div class="thumb-wrap"><img alt="" loading="lazy" decoding="async" draggable="false"><span class="thumb-fallback"></span></div>',
      '<div class="task-main"><div class="task-name"></div><div class="task-sub"><span class="format-badge"></span><span class="task-sub-text"></span></div></div>',
      '<div class="task-original"><span class="cell-label">原始</span><span class="cell-value"></span></div>',
      '<div class="task-result"><span class="cell-label">压缩后</span><div class="result-line"><span class="result-size"></span><span class="result-saving"></span></div><div class="result-bar"><i></i></div></div>',
      '<div class="task-status"></div>',
      `<button class="task-remove" type="button" title="从列表移除" aria-label="从列表移除">${REMOVE_ICON}</button>`
    ].join('');

    const row = {
      el,
      id: task.id,
      sig: '',
      thumb: el.querySelector('.thumb-wrap'),
      img: el.querySelector('.thumb-wrap img'),
      fallback: el.querySelector('.thumb-fallback'),
      name: el.querySelector('.task-name'),
      badge: el.querySelector('.format-badge'),
      sub: el.querySelector('.task-sub-text'),
      orig: el.querySelector('.task-original .cell-value'),
      result: el.querySelector('.task-result'),
      resultSize: el.querySelector('.result-size'),
      saving: el.querySelector('.result-saving'),
      bar: el.querySelector('.result-bar i'),
      status: el.querySelector('.task-status'),
      remove: el.querySelector('.task-remove')
    };
    row.img.addEventListener('load', () => row.thumb.classList.remove('no-thumb'));
    row.img.addEventListener('error', () => {
      row.thumb.classList.add('no-thumb');
      // During a batch the server refuses thumbnail work. Clear the URL so the
      // busy=false state refresh triggers a retry instead of caching the failure.
      if (ui.state && (ui.state.busy || ui.actionLock || ui.uploading)) row.img.dataset.url = '';
    });
    el.addEventListener('click', (event) => {
      if (event.target.closest('.task-remove')) return;
      openPreview(row.id);
    });
    el.addEventListener('keydown', (event) => {
      if (event.target !== el) return;
      if (event.key === 'Enter' || event.key === ' ') {
        event.preventDefault();
        openPreview(row.id);
      }
    });
    row.remove.addEventListener('click', (event) => {
      event.stopPropagation();
      removeTask(row.id);
    });
    return row;
  }

  function updateRow(row, task, busy) {
    row.el.dataset.status = task.status;
    row.el.classList.toggle('is-running', task.status === 'running');
    row.el.classList.toggle('is-busy', busy || ui.actionLock);
    row.remove.disabled = busy || ui.actionLock || ui.uploading;
    const label = statusLabel(task);
    row.el.setAttribute('aria-label', `${task.name}，${label}，按回车预览`);
    setText(row.name, task.name);
    row.name.title = task.name;
    const converted = isConvertedToJpeg(task);
    setText(row.badge, converted ? convertedBadgeLabel(task.format, task.outputFormat, false) : task.format.toUpperCase());
    row.badge.className = converted ? 'format-badge converted' : `format-badge ${task.format}`;
    setText(row.sub, subParts(task));
    row.sub.classList.toggle('task-error', !!task.error);
    row.sub.title = task.error || subParts(task);
    setText(row.orig, formatBytes(task.size));
    setText(row.fallback, task.format.toUpperCase());

    if (task.status === 'done') {
      row.result.classList.remove('is-pending');
      setText(row.resultSize, formatBytes(task.outputSize));
      if (task.keptOriginal) {
        row.saving.classList.add('kept');
        setText(row.saving, '未变小');
        row.bar.style.width = '0%';
      } else {
        row.saving.classList.remove('kept');
        setText(row.saving, `−${formatPercent(task.savedPercent)}`);
        row.bar.style.width = `${clamp(task.savedPercent, 2, 100)}%`;
      }
    } else {
      row.result.classList.add('is-pending');
      setText(row.resultSize, task.status === 'running' ? '处理中' : task.status === 'error' ? '未生成' : '—');
      setText(row.saving, '');
      row.saving.classList.remove('kept');
      row.bar.style.width = '0%';
    }
    setText(row.status, label);

    // While a batch is running, keep showing the original thumbnail. Decoding
    // every output just to shrink it would steal CPU from the actual batch.
    // After the run, is-busy flips and every completed row swaps to its output.
    const kind = task.status === 'done' && task.outputPath && !busy ? 'out' : 'orig';
    const url = apiUrl('/api/thumb', { id: task.id, kind, v: task.version || 1 });
    if (row.img.dataset.url !== url) {
      row.img.dataset.url = url;
      row.thumb.classList.remove('no-thumb');
      row.img.src = url;
    }
  }

  function renderQueue(st) {
    const has = st.tasks.length > 0;
    document.body.classList.toggle('has-tasks', has);
    dom.emptyState.hidden = has;
    dom.taskList.hidden = !has;
    dom.addMoreBtn.hidden = !has;
    dom.clearBtn.hidden = !has;
    setText(dom.queueCount, String(st.summary.total));

    if (!has) setText(dom.queueSubtitle, '添加图片后，会显示在这里');
    else if (st.busy) setText(dom.queueSubtitle, st.cancelRequested ? '正在取消，等待进行中的图片完成…' : `正在处理 · ${st.runFinished} / ${st.runTotal}`);
    else if (st.summary.done === st.summary.total) setText(dom.queueSubtitle, '全部处理完成 · 点击任意图片可对比预览');
    else if (st.summary.done > 0) setText(dom.queueSubtitle, `已完成 ${st.summary.done} / ${st.summary.total} 张 · 点击已完成的图片可预览`);
    else if (st.summary.failed > 0) setText(dom.queueSubtitle, `有 ${st.summary.failed} 张未处理 · 可重新开始，或先移除它们`);
    else setText(dom.queueSubtitle, `共 ${st.summary.total} 张 · 准备好后点击「开始压缩」`);

    const seen = new Set();
    let prev = null;
    const lockRow = !!(st.busy || ui.actionLock || ui.uploading);
    for (const task of st.tasks) {
      let row = ui.rows.get(task.id);
      if (!row) {
        row = createRow(task);
        ui.rows.set(task.id, row);
      }
      const sig = taskSig(task);
      if (row.sig !== sig || row.el.classList.contains('is-busy') !== lockRow) {
        updateRow(row, task, st.busy);
        row.sig = sig;
      }
      const targetNext = prev ? prev.nextSibling : dom.taskList.firstChild;
      if (row.el !== targetNext) dom.taskList.insertBefore(row.el, targetNext);
      prev = row.el;
      seen.add(task.id);
    }
    for (const [id, row] of Array.from(ui.rows.entries())) {
      if (!seen.has(id)) {
        row.el.remove();
        ui.rows.delete(id);
      }
    }
    if (!dom.previewModal.hidden && !seen.has(ui.preview.id)) closePreview();
  }

  // ---------- action bar ----------
  function renderActionBar(st) {
    const has = st.tasks.length > 0;
    dom.actionBar.hidden = !has;
    if (!has) return;
    const s = st.summary;
    const pendingCount = s.total - s.done;
    const total = st.runTotal > 0 ? st.runTotal : s.total;
    const finished = st.runFinished || 0;
    const allDone = s.total > 0 && s.done === s.total;

    if (st.busy) {
      dom.startBtn.hidden = true;
      dom.cancelBtn.hidden = false;
      const running = st.tasks.find((t) => t.status === 'running');
      if (st.cancelRequested) {
        setText(dom.progressText, `正在取消，等待进行中的图片完成…`);
      } else if (running) {
        setText(dom.progressText, `${running.stage || '压缩中'}：${running.name}`);
      } else {
        setText(dom.progressText, '正在压缩…');
      }
      const pct = total > 0 ? Math.round((finished / total) * 100) : 0;
      setText(dom.progressPercent, `${pct}%`);
      dom.progressFill.style.width = `${pct}%`;
      dom.progressTrack.setAttribute('aria-valuenow', String(pct));
    } else {
      dom.startBtn.hidden = false;
      dom.cancelBtn.hidden = true;
      let label = `开始压缩 · ${pendingCount} 张`;
      if (allDone) label = '重新压缩';
      else if (s.done > 0 && pendingCount > 0) label = `继续压缩 · ${pendingCount} 张`;
      setText(dom.startBtnLabel, label);
      let progressLabel = '准备压缩';
      if (st.cancelled) progressLabel = `已取消 · 本次完成 ${finished} / ${total} 张`;
      else if (s.done > 0 && s.failed > 0) progressLabel = `处理完成 ${s.done} 张 · ${s.failed} 张未处理`;
      else if (s.done > 0) progressLabel = `已完成 ${s.done} 张 · 节省 ${formatBytes(s.savedBytes)}`;
      else if (s.failed > 0) progressLabel = `${s.failed} 张未处理 · 点击图片查看原因`;
      setText(dom.progressText, progressLabel);
      const pct = st.cancelled
        ? (total > 0 ? Math.round((finished / total) * 100) : 0)
        : (s.total > 0 ? Math.round((s.done / s.total) * 100) : 0);
      setText(dom.progressPercent, `${pct}%`);
      dom.progressFill.style.width = `${pct}%`;
      dom.progressTrack.setAttribute('aria-valuenow', String(pct));
    }
    setText(dom.progressOutputDir, st.outputDir || '—');
  }

  // ---------- completion banner ----------
  function hideBanner() {
    ui.banner = null;
    dom.completionBanner.hidden = true;
    dom.completionBanner.dataset.previewId = '';
  }

  function showBanner(title, text, previewId) {
    ui.banner = { title, text, previewId };
    setText(dom.completionTitle, title);
    setText(dom.completionText, text);
    dom.completionBanner.dataset.previewId = previewId || '';
    dom.completionPreviewBtn.hidden = !previewId;
    dom.completionBanner.hidden = false;
  }

  function handleRunFinished(st) {
    const s = st.summary;
    const doneTasks = st.tasks.filter((t) => t.status === 'done');
    const newlyDone = st.tasks.find((t) => t.status === 'done' && t.completedRun === st.finishedRunId) || doneTasks[0] || null;

    if (st.cancelled) {
      hideBanner();
      showToast(`已取消。本次已处理 ${st.runFinished} / ${st.runTotal} 张，已完成文件已保存。`, 'warn', { duration: 6500 });
      return;
    }
    if (s.done === 0) {
      hideBanner();
      showToast(`没有生成压缩文件：${s.failed} 张图片未处理，请查看队列中的原因。`, 'error', { duration: 7000 });
      return;
    }

    const previewId = newlyDone ? newlyDone.id : doneTasks[0].id;
    const title = s.failed > 0 ? `已完成 ${s.done} 张，${s.failed} 张未处理` : '压缩完成';
    const text = `节省 ${formatBytes(Math.max(0, s.savedBytes))}（${formatPercent(s.savedPercent)}）· 用时 ${formatDuration(st.elapsedMs)} · 点击图片可对比预览`;
    showBanner(title, text, previewId);

    if (st.runTotal === 1 && s.failed === 0 && newlyDone) {
      if (!isAnyModalOpen()) openPreview(previewId);
      return;
    }
    if (doneTasks.length > 1 || st.runTotal > 1) {
      showToast(`压缩完成：${s.done} 张，节省 ${formatBytes(Math.max(0, s.savedBytes))}（${formatPercent(s.savedPercent)}）。`, s.failed > 0 ? 'warn' : 'success', { duration: 4800 });
    }
  }

  // ---------- preview modal ----------
  function currentTask() {
    if (!ui.preview.id || !ui.state) return null;
    return ui.state.tasks.find((t) => t.id === ui.preview.id) || null;
  }

  function isAnyModalOpen() {
    return !dom.previewModal.hidden || !dom.aboutModal.hidden;
  }

  function setModalBody(open) {
    document.body.style.overflow = open ? 'hidden' : '';
  }

  function setSegmentedActive(group, attr, value) {
    for (const btn of group.querySelectorAll('.seg-btn')) {
      const active = btn.dataset[attr] === value;
      btn.classList.toggle('active', active);
      btn.setAttribute('aria-checked', active ? 'true' : 'false');
    }
  }

  function setViewMode(mode) {
    if (!['compare', 'after', 'before'].includes(mode)) mode = 'compare';
    const prevMode = ui.preview.viewMode;
    let ratios = null;
    if (!ui.preview.fitMode) {
      const prevVp = prevMode === 'after' ? dom.afterViewport : dom.beforeViewport;
      const fallbackVp = prevMode === 'after' ? dom.beforeViewport : dom.afterViewport;
      ratios = captureScrollRatios(isViewportInteractive(prevVp) ? prevVp : fallbackVp);
    }
    stopPreviewDrag();
    ui.preview.syncLock = null;
    ui.preview.viewMode = mode;
    setSegmentedActive(dom.viewModeGroup, 'view', mode);
    dom.previewStage.className = `preview-stage view-${mode}`;
    applyPreviewLayout();
    if (!ui.preview.fitMode && ratios) {
      if (mode !== 'after' && isViewportInteractive(dom.beforeViewport)) applyScrollRatios(dom.beforeViewport, ratios);
      if (mode !== 'before' && isViewportInteractive(dom.afterViewport)) applyScrollRatios(dom.afterViewport, ratios);
    }
    updatePanCursors();
  }

  function setSrc(img, url) {
    if (!url) {
      if (img.dataset.src) {
        img.dataset.src = '';
        img.removeAttribute('src');
      }
      return;
    }
    if (img.dataset.src !== url) {
      img.dataset.src = url;
      img.src = url;
    }
  }

  function revokeLiveBlob() {
    if (ui.preview.liveBlobUrl) {
      URL.revokeObjectURL(ui.preview.liveBlobUrl);
      ui.preview.liveBlobUrl = '';
    }
  }

  function cancelLivePreview(clearResult = true) {
    if (ui.preview.liveTimer) {
      clearTimeout(ui.preview.liveTimer);
      ui.preview.liveTimer = null;
    }
    if (ui.preview.liveCtrl) {
      ui.preview.liveCtrl.abort();
      ui.preview.liveCtrl = null;
    }
    ui.preview.liveSeq += 1;
    ui.preview.liveLoading = false;
    dom.afterImg.classList.remove('is-loading');
    if (clearResult) {
      revokeLiveBlob();
      ui.preview.liveKey = '';
      ui.preview.liveData = null;
      ui.preview.liveErr = '';
    }
  }

  function livePreviewKey(task) {
    return `${task.id}|${ui.settings.quality}|${ui.settings.pngMode}|${ui.settings.pngToJpeg ? 1 : 0}`;
  }

  function applyLivePreviewUI(task) {
    const d = ui.preview.liveData;
    const loading = ui.preview.liveLoading;
    const err = ui.preview.liveErr;
    const hasBlob = !!(d && ui.preview.liveBlobUrl);
    const converted = !!(d && d.format && d.format !== task.format);

    setText(dom.previewFormat, converted ? convertedBadgeLabel(task.format, d.format, true) : task.format.toUpperCase());
    dom.previewFormat.className = converted ? 'format-badge converted' : `format-badge ${task.format}`;
    setText(dom.previewPath, task.relDir ? `${task.relDir} / ${task.name}（实时预览 · 未写入文件）` : `${task.name}（实时预览 · 未写入文件）`);
    setText(dom.afterSize, hasBlob ? formatBytes(d.size) : (loading ? '计算中…' : '—'));
    setText(dom.metaOutput, hasBlob ? `预计 ${formatBytes(d.size)}` : '预计 —');
    setText(dom.metaPixels, hasBlob && d.width > 0 ? `尺寸 ${d.width} × ${d.height}` : '尺寸 —');
    dom.metaSaved.hidden = !hasBlob;
    dom.afterSaving.hidden = !(hasBlob && !d.keptOriginal);
    if (hasBlob) {
      const savedBytes = Math.max(0, d.origSize - d.size);
      const savedPct = d.origSize > 0 ? ((d.origSize - d.size) / d.origSize) * 100 : 0;
      setText(dom.metaSaved, d.keptOriginal ? '未变小 · 将保留原图' : `预计节省 ${formatBytes(savedBytes)}（${formatPercent(savedPct)}）`);
      setText(dom.afterSaving, `−${formatPercent(savedPct)}`);
      if (loading) {
        setText(dom.metaNote, '正在更新实时预览…');
      } else if (d.keptOriginal) {
        setText(dom.metaNote, '当前参数下未变小，实际压缩将保留原图字节');
      } else if (converted) {
        setText(dom.metaNote, `实时预览（${Math.round(d.elapsedMs)} ms）· 将转为 ${d.format.toUpperCase()}，尚未写入磁盘`);
      } else {
        setText(dom.metaNote, `实时预览（${Math.round(d.elapsedMs)} ms）· 尚未写入磁盘`);
      }
      setSrc(dom.afterImg, ui.preview.liveBlobUrl);
      dom.afterImg.classList.toggle('is-loading', loading);
      dom.afterPlaceholder.hidden = true;
    } else {
      setSrc(dom.afterImg, '');
      dom.afterImg.classList.remove('is-loading');
      dom.afterPlaceholder.hidden = false;
      if (err) {
        setText(dom.metaNote, `预览失败：${err}`);
        setText(dom.afterPlaceholderTitle, '无法生成实时预览');
        setText(dom.afterPlaceholderText, err);
      } else {
        setText(dom.metaNote, '正在生成实时预览…');
        setText(dom.afterPlaceholderTitle, '正在生成实时预览…');
        setText(dom.afterPlaceholderText, '仅在内存中压缩这一张，不会写入输出目录。');
      }
    }
    dom.previewHint.lastElementChild.textContent = '拖动上方质量滑块或切换选项可实时对比；滚轮缩放、左键拖动平移（并排同步），双击切换 1:1。';
  }

  function scheduleLivePreview(task, delayMs = 180) {
    if (!task || dom.previewModal.hidden) return;
    if (ui.state && ui.state.busy) return;
    const key = livePreviewKey(task);
    if (ui.preview.liveKey === key && (ui.preview.liveData || ui.preview.liveLoading)) {
      applyLivePreviewUI(task);
      return;
    }
    if (ui.preview.liveTimer) {
      clearTimeout(ui.preview.liveTimer);
      ui.preview.liveTimer = null;
    }
    if (ui.preview.liveCtrl) {
      ui.preview.liveCtrl.abort();
      ui.preview.liveCtrl = null;
    }
    ui.preview.liveKey = key;
    ui.preview.liveErr = '';
    ui.preview.liveLoading = true;
    const seq = ++ui.preview.liveSeq;
    applyLivePreviewUI(task);

    const run = async () => {
      ui.preview.liveTimer = null;
      const ctrl = new AbortController();
      ui.preview.liveCtrl = ctrl;
      try {
        const url = apiUrl('/api/live-preview', {
          id: task.id,
          q: ui.settings.quality,
          pngMode: ui.settings.pngMode,
          pngToJpeg: ui.settings.pngToJpeg ? '1' : '0'
        });
        const res = await fetch(url, { signal: ctrl.signal });
        if (seq !== ui.preview.liveSeq || dom.previewModal.hidden) return;
        if (!res.ok) {
          let message = `预览失败（HTTP ${res.status}）`;
          try {
            const payload = await res.json();
            if (payload && payload.error) message = payload.error;
          } catch (_) { /* keep status text */ }
          ui.preview.liveErr = message;
          ui.preview.liveData = null;
          revokeLiveBlob();
          ui.preview.liveLoading = false;
          applyLivePreviewUI(currentTask() || task);
          return;
        }
        const blob = await res.blob();
        if (seq !== ui.preview.liveSeq || dom.previewModal.hidden) return;
        const nextUrl = URL.createObjectURL(blob);
        revokeLiveBlob();
        ui.preview.liveBlobUrl = nextUrl;
        ui.preview.liveData = {
          size: Number(res.headers.get('X-Preview-Size')) || blob.size,
          origSize: Number(res.headers.get('X-Preview-Orig-Size')) || task.size,
          format: res.headers.get('X-Preview-Format') || task.format,
          width: Number(res.headers.get('X-Preview-Width')) || 0,
          height: Number(res.headers.get('X-Preview-Height')) || 0,
          keptOriginal: res.headers.get('X-Preview-Kept-Original') === '1',
          elapsedMs: Number(res.headers.get('X-Preview-Elapsed-Ms')) || 0
        };
        ui.preview.liveErr = '';
        ui.preview.liveLoading = false;
        if (ui.preview.liveCtrl === ctrl) ui.preview.liveCtrl = null;
        applyLivePreviewUI(currentTask() || task);
        applyPreviewLayout();
      } catch (err) {
        if (err && err.name === 'AbortError') return;
        if (seq !== ui.preview.liveSeq || dom.previewModal.hidden) return;
        ui.preview.liveErr = errorText(err);
        ui.preview.liveData = null;
        revokeLiveBlob();
        ui.preview.liveLoading = false;
        applyLivePreviewUI(currentTask() || task);
      }
    };

    if (delayMs > 0) ui.preview.liveTimer = setTimeout(run, delayMs);
    else run();
  }

  function openPreview(id, opts = {}) {
    const task = ui.state && ui.state.tasks.find((t) => t.id === id);
    if (!task) return;
    dismissAllToasts('upload-progress');
    cancelLivePreview(true);
    stopPreviewDrag();
    ui.preview.syncLock = null;
    ui.preview.refW = 0;
    ui.preview.refH = 0;
    dom.beforeViewport.classList.remove('can-pan', 'is-dragging');
    dom.afterViewport.classList.remove('can-pan', 'is-dragging');
    dom.beforeViewport.scrollLeft = 0;
    dom.beforeViewport.scrollTop = 0;
    dom.afterViewport.scrollLeft = 0;
    dom.afterViewport.scrollTop = 0;
    ui.preview.id = id;
    ui.preview.viewMode = 'compare';
    ui.preview.fitMode = true;
    ui.preview.zoom = 100;
    ui.preview.fitBefore = 0;
    ui.preview.fitAfter = 0;
    ui.preview.refW = 0;
    ui.preview.refH = 0;
    if (!opts.keepFocus) ui.preview.lastFocus = document.activeElement;
    dom.beforeImg.dataset.src = '';
    dom.afterImg.dataset.src = '';
    dom.beforeImg.removeAttribute('src');
    dom.afterImg.removeAttribute('src');
    dom.zoomRange.value = '100';
    setSegmentedActive(dom.viewModeGroup, 'view', 'compare');
    dom.previewModal.hidden = false;
    setModalBody(true);
    refreshPreviewFromState();
    applyPreviewLayout();
    setTimeout(() => { if (!dom.previewModal.hidden) dom.previewCloseBtn.focus(); }, 20);
  }

  function closePreview() {
    if (dom.previewModal.hidden) return;
    cancelLivePreview(true);
    fetch(apiUrl('/api/live-preview'), { method: 'DELETE' }).catch(() => {});
    stopPreviewDrag();
    ui.preview.syncLock = null;
    ui.preview.refW = 0;
    ui.preview.refH = 0;
    dom.beforeViewport.classList.remove('can-pan', 'is-dragging');
    dom.afterViewport.classList.remove('can-pan', 'is-dragging');
    dom.beforeViewport.scrollLeft = 0;
    dom.beforeViewport.scrollTop = 0;
    dom.afterViewport.scrollLeft = 0;
    dom.afterViewport.scrollTop = 0;
    dom.previewModal.hidden = true;
    ui.preview.id = null;
    setSrc(dom.beforeImg, '');
    setSrc(dom.afterImg, '');
    setModalBody(!dom.aboutModal.hidden);
    const back = ui.preview.lastFocus;
    ui.preview.lastFocus = null;
    if (back && typeof back.focus === 'function' && document.contains(back)) setTimeout(() => back.focus(), 0);
  }

  function openAbout() {
    dismissAllToasts('upload-progress');
    ui.aboutOpen = true;
    dom.aboutModal.hidden = false;
    setModalBody(true);
    setTimeout(() => { if (!dom.aboutModal.hidden) dom.aboutCloseBtn.focus(); }, 20);
  }

  function closeAbout() {
    if (dom.aboutModal.hidden) return;
    dom.aboutModal.hidden = true;
    ui.aboutOpen = false;
    setModalBody(!dom.previewModal.hidden);
    dom.aboutBtn.focus();
  }

  function refreshPreviewFromState(force = false) {
    const task = currentTask();
    if (!task) { closePreview(); return; }
    const busy = !!(ui.state && ui.state.busy);
    const isDone = task.status === 'done' && !!task.outputPath;
    const canLive = !isDone && task.status !== 'error' && !busy;

    setText(dom.previewTitle, task.name);
    dom.previewTitle.title = task.name;
    setText(dom.beforeSize, formatBytes(task.size));
    setText(dom.metaOriginal, `原始大小 ${formatBytes(task.size)}`);
    dom.beforeImg.alt = `压缩前的图片：${task.name}`;
    dom.afterImg.alt = `压缩后的图片：${task.name}`;
    setSrc(dom.beforeImg, apiUrl('/api/preview', { id: task.id, kind: 'orig' }));
    dom.previewOpenFolderBtn.hidden = !isDone;
    dom.previewOpenFolderBtn.disabled = !isDone;
    dom.liveParamsBar.hidden = !canLive;
    dom.previewPngToJpegWrap.hidden = !(canLive && task.format === 'png');

    if (canLive) {
      scheduleLivePreview(task, 0);
      applyPreviewLayout();
      return;
    }

    cancelLivePreview(true);
    setText(dom.previewPath, isDone ? task.outputPath : (task.relDir ? `${task.relDir} / ${task.name}` : task.name));
    dom.previewPath.title = isDone ? task.outputPath : task.name;
    const converted = isConvertedToJpeg(task);
    setText(dom.previewFormat, converted ? convertedBadgeLabel(task.format, task.outputFormat, true) : task.format.toUpperCase());
    dom.previewFormat.className = converted ? 'format-badge converted' : `format-badge ${task.format}`;
    setText(dom.afterSize, isDone ? formatBytes(task.outputSize) : '—');
    setText(dom.metaOutput, isDone ? `压缩后 ${formatBytes(task.outputSize)}` : '压缩后 —');
    setText(dom.metaPixels, isDone && task.width > 0 ? `尺寸 ${task.width} × ${task.height}` : '尺寸 —');
    dom.metaSaved.hidden = !isDone;
    dom.afterSaving.hidden = !(isDone && !task.keptOriginal);
    if (isDone) {
      setText(dom.metaSaved, task.keptOriginal ? '未变小 · 已保留原图' : `已节省 ${formatBytes(Math.max(0, task.savedBytes))}（${formatPercent(task.savedPercent)}）`);
      setText(dom.afterSaving, `−${formatPercent(task.savedPercent)}`);
      setText(dom.metaNote, task.keptOriginal ? '输出保留原图字节，包含原图元数据' : (converted ? (task.format === 'heic' ? 'HEIC 已转为 JPG（保留原图色彩配置）' : '照片型 PNG 已智能转为 JPG（保留原图色彩配置）') : '右侧是实际保存的压缩文件'));
    } else if (task.error) {
      setText(dom.metaNote, `未处理：${task.error}`);
    } else if (task.status === 'running' || busy) {
      setText(dom.metaNote, '正在压缩，完成后会自动出现在右侧');
    } else {
      setText(dom.metaNote, '');
    }

    setSrc(dom.afterImg, isDone ? apiUrl('/api/preview', { id: task.id, kind: 'out', v: task.version }) : '');

    dom.afterPlaceholder.hidden = isDone;
    if (!isDone) {
      if (task.status === 'error') {
        setText(dom.afterPlaceholderTitle, '这张图片未能压缩');
        setText(dom.afterPlaceholderText, task.error || '请查看队列中的提示。');
      } else {
        setText(dom.afterPlaceholderTitle, '压缩后预览会出现在这里');
        setText(dom.afterPlaceholderText, '正在处理，完成后会自动更新，无需重新打开。');
      }
    }
    if (task.status === 'error') {
      dom.previewHint.lastElementChild.textContent = '这张图没有生成新文件，原图没有被修改。';
    } else if (isDone && task.keptOriginal) {
      dom.previewHint.lastElementChild.textContent = '重编码后没有变小，因此输出保留原图字节；滚轮缩放、左键拖动平移（并排同步）。';
    } else {
      dom.previewHint.lastElementChild.textContent = '滚轮缩放、左键拖动平移（并排同步）、双击切换 1:1；缩放不会修改图片。';
    }
    applyPreviewLayout();
  }

  function viewportImage(vp) {
    return vp === dom.beforeViewport ? dom.beforeImg : dom.afterImg;
  }

  function peerViewport(vp) {
    return vp === dom.beforeViewport ? dom.afterViewport : dom.beforeViewport;
  }

  function isViewportInteractive(vp) {
    if (!vp || dom.previewModal.hidden || vp.clientWidth === 0) return false;
    if (vp === dom.afterViewport && !dom.afterPlaceholder.hidden) return false;
    const img = viewportImage(vp);
    return !!(img && img.getAttribute('src') && img.naturalWidth > 0);
  }

  function isPointOnScrollbar(vp, clientX, clientY) {
    const rect = vp.getBoundingClientRect();
    return clientX >= rect.left + vp.clientWidth || clientY >= rect.top + vp.clientHeight;
  }

  function canPanViewport(vp) {
    return isViewportInteractive(vp) && (vp.scrollWidth > vp.clientWidth + 1 || vp.scrollHeight > vp.clientHeight + 1);
  }

  function updatePanCursors() {
    dom.beforeViewport.classList.toggle('can-pan', canPanViewport(dom.beforeViewport));
    dom.afterViewport.classList.toggle('can-pan', canPanViewport(dom.afterViewport));
  }

  function stopPreviewDrag() {
    const drag = ui.preview.drag;
    if (drag) {
      try { drag.vp.releasePointerCapture(drag.pointerId); } catch (_) { /* ignore */ }
      ui.preview.drag = null;
    }
    dom.beforeViewport.classList.remove('is-dragging');
    dom.afterViewport.classList.remove('is-dragging');
  }

  function syncScroll(srcVp, dstVp) {
    if (!srcVp || !dstVp || srcVp === dstVp || ui.preview.viewMode !== 'compare') return;
    if (srcVp.clientWidth === 0 || dstVp.clientWidth === 0 || !isViewportInteractive(dstVp)) return;
    const srcMaxX = srcVp.scrollWidth - srcVp.clientWidth;
    const srcMaxY = srcVp.scrollHeight - srcVp.clientHeight;
    const dstMaxX = dstVp.scrollWidth - dstVp.clientWidth;
    const dstMaxY = dstVp.scrollHeight - dstVp.clientHeight;
    const targetX = srcMaxX > 0 && dstMaxX > 0 ? Math.round((srcVp.scrollLeft / srcMaxX) * dstMaxX) : 0;
    const targetY = srcMaxY > 0 && dstMaxY > 0 ? Math.round((srcVp.scrollTop / srcMaxY) * dstMaxY) : 0;
    if (Math.abs(dstVp.scrollLeft - targetX) <= 0.5 && Math.abs(dstVp.scrollTop - targetY) <= 0.5) return;
    dstVp.scrollLeft = targetX;
    dstVp.scrollTop = targetY;
    ui.preview.syncLock = { vp: dstVp, left: dstVp.scrollLeft, top: dstVp.scrollTop, until: performance.now() + 140 };
  }

  function syncPeerScroll(srcVp) {
    syncScroll(srcVp, peerViewport(srcVp));
  }

  function captureScrollRatios(vp) {
    if (!vp || !isViewportInteractive(vp)) return null;
    const maxX = vp.scrollWidth - vp.clientWidth;
    const maxY = vp.scrollHeight - vp.clientHeight;
    return {
      rx: maxX > 0 ? clamp(vp.scrollLeft / maxX, 0, 1) : 0.5,
      ry: maxY > 0 ? clamp(vp.scrollTop / maxY, 0, 1) : 0.5
    };
  }

  function applyScrollRatios(vp, ratios) {
    if (!vp || !ratios) return;
    const maxX = Math.max(0, vp.scrollWidth - vp.clientWidth);
    const maxY = Math.max(0, vp.scrollHeight - vp.clientHeight);
    vp.scrollLeft = Math.round(ratios.rx * maxX);
    vp.scrollTop = Math.round(ratios.ry * maxY);
  }

  function captureZoomAnchor(vp, clientX, clientY) {
    if (!vp || !isViewportInteractive(vp)) return null;
    const vpRect = vp.getBoundingClientRect();
    const imgRect = viewportImage(vp).getBoundingClientRect();
    if (imgRect.width <= 0 || imgRect.height <= 0) return null;
    const x = clientX == null ? vpRect.left + vp.clientWidth / 2 : clientX;
    const y = clientY == null ? vpRect.top + vp.clientHeight / 2 : clientY;
    return {
      vp,
      px: x - vpRect.left,
      py: y - vpRect.top,
      u: clamp((x - imgRect.left) / imgRect.width, 0, 1),
      v: clamp((y - imgRect.top) / imgRect.height, 0, 1)
    };
  }

  function restoreZoomAnchor(anchor) {
    if (!anchor) return;
    const vpRect = anchor.vp.getBoundingClientRect();
    const imgRect = viewportImage(anchor.vp).getBoundingClientRect();
    if (imgRect.width <= 0 || imgRect.height <= 0) return;
    const currX = (imgRect.left - vpRect.left) + anchor.u * imgRect.width;
    const currY = (imgRect.top - vpRect.top) + anchor.v * imgRect.height;
    anchor.vp.scrollLeft += currX - anchor.px;
    anchor.vp.scrollTop += currY - anchor.py;
    syncPeerScroll(anchor.vp);
  }

  function primaryAnchorViewport() {
    if (ui.preview.viewMode === 'after') return dom.afterViewport;
    if (ui.preview.viewMode === 'before') return dom.beforeViewport;
    if (isViewportInteractive(dom.beforeViewport)) return dom.beforeViewport;
    return dom.afterViewport;
  }

  function visibleImageEntries() {
    const entries = [];
    if (ui.preview.viewMode !== 'after') entries.push({ img: dom.beforeImg, vp: dom.beforeViewport, key: 'before' });
    if (ui.preview.viewMode !== 'before') entries.push({ img: dom.afterImg, vp: dom.afterViewport, key: 'after' });
    return entries;
  }

  function previewRefDimensions() {
    const bOk = !!(dom.beforeImg.getAttribute('src') && dom.beforeImg.naturalWidth > 0);
    const aOk = !!(dom.afterImg.getAttribute('src') && dom.afterImg.naturalWidth > 0 && dom.afterPlaceholder.hidden);
    if (bOk && aOk) {
      const bAspect = dom.beforeImg.naturalWidth / dom.beforeImg.naturalHeight;
      const aAspect = dom.afterImg.naturalWidth / dom.afterImg.naturalHeight;
      if (Math.abs(bAspect / aAspect - 1) < 0.05) {
        return {
          w: Math.max(dom.beforeImg.naturalWidth, dom.afterImg.naturalWidth),
          h: Math.max(dom.beforeImg.naturalHeight, dom.afterImg.naturalHeight)
        };
      }
    }
    return null;
  }

  function applyPreviewLayout() {
    if (dom.previewModal.hidden) return;
    dom.previewStage.className = `preview-stage view-${ui.preview.viewMode}`;
    const sharedRef = previewRefDimensions();
    if (sharedRef) {
      if (!ui.preview.fitMode && ui.preview.refW > 0 && sharedRef.w !== ui.preview.refW) {
        ui.preview.zoom = clamp(ui.preview.zoom * (ui.preview.refW / sharedRef.w), ZOOM_MIN, ZOOM_MAX);
      }
      ui.preview.refW = sharedRef.w;
      ui.preview.refH = sharedRef.h;
    } else if (ui.preview.refW === 0) {
      if (dom.beforeImg.getAttribute('src') && dom.beforeImg.naturalWidth > 0) {
        ui.preview.refW = dom.beforeImg.naturalWidth;
        ui.preview.refH = dom.beforeImg.naturalHeight;
      } else if (dom.afterImg.getAttribute('src') && dom.afterImg.naturalWidth > 0 && dom.afterPlaceholder.hidden) {
        ui.preview.refW = dom.afterImg.naturalWidth;
        ui.preview.refH = dom.afterImg.naturalHeight;
      }
    }
    let primaryPercent = 100;
    for (const entry of visibleImageEntries()) {
      const { img, vp, key } = entry;
      if (vp.clientWidth === 0 || vp.clientHeight === 0) continue;
      if (!img.getAttribute('src') || !img.naturalWidth) continue;
      const nw = sharedRef ? sharedRef.w : img.naturalWidth;
      const nh = sharedRef ? sharedRef.h : img.naturalHeight;
      let w, h;
      if (ui.preview.fitMode) {
        const availW = Math.max(40, vp.clientWidth - 30);
        const availH = Math.max(40, vp.clientHeight - 30);
        const scale = Math.min(1, availW / nw, availH / nh);
        w = Math.max(1, Math.floor(nw * scale));
        h = Math.max(1, Math.floor(nh * scale));
        const rawPct = scale * 100;
        if (key === 'before') ui.preview.fitBefore = rawPct;
        else ui.preview.fitAfter = rawPct;
      } else {
        w = Math.max(1, Math.round(nw * ui.preview.zoom / 100));
        h = Math.max(1, Math.round(nh * ui.preview.zoom / 100));
      }
      img.style.width = `${w}px`;
      img.style.height = `${h}px`;
    }

    if (ui.preview.viewMode === 'after') {
      primaryPercent = ui.preview.fitAfter || ui.preview.fitBefore || 100;
    } else if (ui.preview.viewMode === 'before') {
      primaryPercent = ui.preview.fitBefore || 100;
    } else if (dom.afterImg.getAttribute('src') && dom.afterImg.naturalWidth) {
      primaryPercent = ui.preview.fitAfter || ui.preview.fitBefore || 100;
    } else {
      primaryPercent = ui.preview.fitBefore || 100;
    }

    if (ui.preview.fitMode) {
      const roundedFit = Math.max(1, Math.round(primaryPercent));
      setText(dom.zoomLabel, '适应窗口');
      dom.zoomRange.value = String(clamp(roundedFit, ZOOM_MIN, ZOOM_MAX));
      dom.zoomRange.setAttribute('aria-valuetext', `适应窗口（约 ${roundedFit}%）`);
    } else {
      const disp = Math.round(ui.preview.zoom);
      setText(dom.zoomLabel, `${disp}%`);
      dom.zoomRange.value = String(clamp(disp, ZOOM_MIN, ZOOM_MAX));
      dom.zoomRange.setAttribute('aria-valuetext', `${disp}%`);
    }
    updatePanCursors();
  }

  function currentFitPercent() {
    if (ui.preview.viewMode === 'after') return ui.preview.fitAfter || ui.preview.fitBefore || 100;
    if (ui.preview.viewMode === 'before') return ui.preview.fitBefore || 100;
    if (dom.afterImg.getAttribute('src') && dom.afterImg.naturalWidth) return ui.preview.fitAfter || ui.preview.fitBefore || 100;
    return ui.preview.fitBefore || 100;
  }

  function applyZoomLevel(nextZoom, anchorVp, clientX, clientY) {
    const vp = anchorVp || primaryAnchorViewport();
    const anchor = captureZoomAnchor(vp, clientX, clientY);
    ui.preview.fitMode = false;
    ui.preview.zoom = clamp(Number(nextZoom) || 100, ZOOM_MIN, ZOOM_MAX);
    applyPreviewLayout();
    restoreZoomAnchor(anchor);
    updatePanCursors();
  }

  function setManualZoom(value) {
    applyZoomLevel(Math.round(Number(value) || 100));
  }

  function zoomStep(delta) {
    const base = ui.preview.fitMode ? currentFitPercent() : ui.preview.zoom;
    if (ui.preview.fitMode && delta < 0 && base <= ZOOM_MIN) return;
    let next;
    if (delta > 0) {
      const step = base >= 150 ? 25 : 10;
      next = Math.floor(base / step + 1e-6) * step + step;
    } else {
      const step = base > 150 ? 25 : 10;
      next = Math.ceil(base / step - 1e-6) * step - step;
    }
    applyZoomLevel(next);
  }

  function fitZoom() {
    stopPreviewDrag();
    ui.preview.syncLock = null;
    ui.preview.fitMode = true;
    applyPreviewLayout();
    dom.beforeViewport.scrollLeft = 0;
    dom.beforeViewport.scrollTop = 0;
    dom.afterViewport.scrollLeft = 0;
    dom.afterViewport.scrollTop = 0;
    updatePanCursors();
  }

  function bindPreviewViewport(vp) {
    vp.addEventListener('wheel', (event) => {
      if (dom.previewModal.hidden) return;
      const interactive = isViewportInteractive(vp);
      if (interactive || event.ctrlKey) event.preventDefault();
      if (!interactive) return;
      const dy = event.deltaMode === 1 ? event.deltaY * 16 : event.deltaMode === 2 ? event.deltaY * 240 : event.deltaY;
      if (dy === 0) return;
      const base = ui.preview.fitMode ? currentFitPercent() : ui.preview.zoom;
      if (dy > 0 && ui.preview.fitMode && base <= ZOOM_MIN) return;
      const factor = Math.pow(1.0015, -clamp(dy, -240, 240));
      const next = clamp(base * factor, ZOOM_MIN, ZOOM_MAX);
      if (Math.abs(next - base) < 0.01) return;
      applyZoomLevel(next, vp, event.clientX, event.clientY);
    }, { passive: false });

    vp.addEventListener('pointerdown', (event) => {
      if (event.button !== 0 || !isViewportInteractive(vp) || isPointOnScrollbar(vp, event.clientX, event.clientY) || !canPanViewport(vp)) return;
      event.preventDefault();
      ui.preview.drag = {
        vp,
        pointerId: event.pointerId,
        startX: event.clientX,
        startY: event.clientY,
        startLeft: vp.scrollLeft,
        startTop: vp.scrollTop
      };
      vp.classList.add('is-dragging');
      try { vp.setPointerCapture(event.pointerId); } catch (_) { /* ignore */ }
    });

    vp.addEventListener('pointermove', (event) => {
      const drag = ui.preview.drag;
      if (!drag || drag.vp !== vp || drag.pointerId !== event.pointerId) return;
      const dx = event.clientX - drag.startX;
      const dy = event.clientY - drag.startY;
      vp.scrollLeft = drag.startLeft - dx;
      vp.scrollTop = drag.startTop - dy;
      syncPeerScroll(vp);
    });

    const endDrag = (event) => {
      const drag = ui.preview.drag;
      if (drag && drag.vp === vp && drag.pointerId === event.pointerId) stopPreviewDrag();
    };
    vp.addEventListener('pointerup', endDrag);
    vp.addEventListener('pointercancel', endDrag);
    vp.addEventListener('lostpointercapture', endDrag);

    vp.addEventListener('scroll', () => {
      if (dom.previewModal.hidden || ui.preview.viewMode !== 'compare') return;
      if (ui.preview.drag && ui.preview.drag.vp !== vp) return;
      const lock = ui.preview.syncLock;
      if (lock && lock.vp === vp && performance.now() < lock.until && Math.abs(vp.scrollLeft - lock.left) <= 1 && Math.abs(vp.scrollTop - lock.top) <= 1) return;
      syncPeerScroll(vp);
    });

    vp.addEventListener('dblclick', (event) => {
      if (!isViewportInteractive(vp) || isPointOnScrollbar(vp, event.clientX, event.clientY)) return;
      event.preventDefault();
      if (ui.preview.fitMode) {
        const target = currentFitPercent() >= 99 ? 200 : 100;
        applyZoomLevel(target, vp, event.clientX, event.clientY);
      } else {
        fitZoom();
      }
    });
  }

  dom.beforeImg.addEventListener('load', applyPreviewLayout);
  dom.afterImg.addEventListener('load', () => {
    applyPreviewLayout();
    if (ui.preview.viewMode === 'compare' && !ui.preview.fitMode && isViewportInteractive(dom.beforeViewport) && isViewportInteractive(dom.afterViewport)) {
      syncScroll(dom.beforeViewport, dom.afterViewport);
    }
  });
  dom.beforeImg.addEventListener('error', applyPreviewLayout);
  dom.afterImg.addEventListener('error', applyPreviewLayout);
  bindPreviewViewport(dom.beforeViewport);
  bindPreviewViewport(dom.afterViewport);

  // ---------- actions ----------
  function addFilesAction() {
    return runAction(async () => {
      if (ui.state && ui.state.busy) return;
      if (ui.uploading) return;
      const res = await window.psInvoke('add_files', '{}');
      if (res && res.message) {
        showToast(res.message, res.level || 'info');
        hideBanner();
        await refreshState();
      }
    });
  }

  function addFolderAction() {
    return runAction(async () => {
      if (ui.state && ui.state.busy) return;
      if (ui.uploading) return;
      const res = await window.psInvoke('add_folder', '{}');
      if (res && res.message) {
        showToast(res.message, res.level || 'info');
        hideBanner();
        await refreshState();
      }
    });
  }

  function removeTask(id) {
    if (ui.state && ui.state.busy) return;
    if (ui.actionLock || ui.uploading) return;
    return runAction(async () => {
      const res = await window.psInvoke('remove', JSON.stringify({ id }));
      if (res && res.message) showToast(res.message, res.level || 'info');
      hideBanner();
      await refreshState();
    });
  }

  function clearTasks() {
    if (ui.state && ui.state.busy) return;
    if (ui.actionLock || ui.uploading) return;
    return runAction(async () => {
      const res = await window.psInvoke('clear', '{}');
      if (res && res.message) showToast(res.message, res.level || 'info');
      hideBanner();
      await refreshState();
    });
  }

  function chooseOutputDir() {
    return runAction(async () => {
      if (ui.state && ui.state.busy) return;
      const res = await window.psInvoke('choose_output', '{}');
      if (res && res.message) showToast(res.message, res.level || 'info');
      await refreshState();
    });
  }

  function startCompression() {
    return runAction(async () => {
      if (ui.state && ui.state.busy) return;
      if (ui.uploading) return;
      await window.psInvoke('start', JSON.stringify({ quality: ui.settings.quality, pngMode: ui.settings.pngMode, pngToJpeg: !!ui.settings.pngToJpeg }));
      hideBanner();
      await refreshState();
    });
  }

  function cancelCompression() {
    if (!ui.state || !ui.state.busy || ui.state.cancelRequested) return;
    return runAction(async () => {
      await window.psInvoke('cancel', '{}');
      await refreshState();
    });
  }

  function openOutputDir() {
    return runAction(async () => { await window.psInvoke('open_output_dir', '{}'); });
  }

  function openTaskOutput(id) {
    return runAction(async () => { await window.psInvoke('open_output', JSON.stringify({ id })); });
  }

  // ---------- drag and drop ----------
  function dragHasFiles(event) {
    const dt = event.dataTransfer;
    if (!dt) return false;
    if (dt.types) {
      for (const type of dt.types) if (type === 'Files') return true;
    }
    return dt.items && dt.items.length > 0;
  }

  function hideDropOverlay() {
    dom.dropOverlay.hidden = true;
    ui.dragDepth = 0;
  }

  function showDropOverlay(blocked) {
    if (isAnyModalOpen()) return;
    dom.dropOverlay.hidden = false;
    setText(dom.dropTitle, blocked ? '压缩进行中，请稍候再拖入' : '松开鼠标，添加到压缩队列');
    setText(dom.dropSub, blocked ? '当前批次完成或取消后，就可以继续添加图片' : '支持 JPG、PNG、HEIC（转 JPG），以及包含图片的整个文件夹');
  }

  function entryFile(entry) {
    return new Promise((resolve, reject) => entry.file(resolve, reject));
  }

  function readAllEntries(reader) {
    return new Promise((resolve, reject) => {
      const all = [];
      const next = () => reader.readEntries((batch) => {
        if (!batch.length) { resolve(all); return; }
        for (const item of batch) all.push(item);
        next();
      }, reject);
      next();
    });
  }

  function collectFromDirectory(dirEntry, relDir, out, budget, stats, depth = 0) {
    if (depth > 24) { stats.skipped += 1; return Promise.resolve(); }
    return readAllEntries(dirEntry.createReader()).then(async (entries) => {
      for (const entry of entries) {
        if (out.length >= budget) { stats.skipped += 1; return; }
        if (entry.isDirectory) {
          await collectFromDirectory(entry, `${relDir}/${entry.name}`, out, budget, stats, depth + 1);
        } else if (entry.isFile) {
          if (!/\.(jpe?g|png|heic|heif)$/i.test(entry.name)) { stats.skipped += 1; continue; }
          try {
            const file = await entryFile(entry);
            if (file.size > ui.boot.maxUploadMB * 1024 * 1024) { stats.tooLarge += 1; stats.skipped += 1; continue; }
            if (file.size === 0) { stats.skipped += 1; continue; }
            out.push({ file, rel: relDir });
          } catch (err) { stats.skipped += 1; }
        }
      }
    }).catch(() => { stats.skipped += 1; });
  }

  async function collectDropFiles(dataTransfer) {
    const entries = [];
    const looseFiles = [];
    const items = dataTransfer && dataTransfer.items ? Array.from(dataTransfer.items) : [];
    for (const item of items) {
      if (item.kind !== 'file') continue;
      const entry = typeof item.webkitGetAsEntry === 'function' ? item.webkitGetAsEntry() : null;
      if (entry) entries.push(entry);
      else {
        const file = item.getAsFile();
        if (file) looseFiles.push(file);
      }
    }
    if (!items.length && dataTransfer && dataTransfer.files) looseFiles.push(...Array.from(dataTransfer.files));

    const stats = { skipped: 0, tooLarge: 0 };
    const remaining = Math.max(0, ui.boot.maxTasks - ((ui.state && ui.state.tasks.length) || 0));
    const out = [];
    for (const file of looseFiles) {
      if (out.length >= remaining) { stats.skipped += 1; continue; }
      if (!/\.(jpe?g|png|heic|heif)$/i.test(file.name)) { stats.skipped += 1; continue; }
      if (file.size > ui.boot.maxUploadMB * 1024 * 1024) { stats.tooLarge += 1; stats.skipped += 1; continue; }
      if (file.size === 0) { stats.skipped += 1; continue; }
      out.push({ file, rel: '' });
    }
    for (const entry of entries) {
      if (out.length >= remaining) { stats.skipped += 1; break; }
      if (entry.isDirectory) {
        await collectFromDirectory(entry, entry.name, out, remaining, stats);
      } else if (entry.isFile) {
        if (!/\.(jpe?g|png|heic|heif)$/i.test(entry.name)) { stats.skipped += 1; continue; }
        try {
          const file = await entryFile(entry);
          if (file.size > ui.boot.maxUploadMB * 1024 * 1024) { stats.tooLarge += 1; stats.skipped += 1; continue; }
          if (file.size === 0) { stats.skipped += 1; continue; }
          out.push({ file, rel: '' });
        } catch (err) { stats.skipped += 1; }
      }
    }
    return { files: out, stats };
  }

  async function uploadOne(file, rel) {
    const url = `/api/upload?name=${encodeURIComponent(file.name)}&rel=${encodeURIComponent(rel || '')}`;
    const res = await fetch(url, {
      method: 'POST',
      headers: { 'X-PicSqueeze-Token': token, 'Content-Type': 'application/octet-stream' },
      body: file
    });
    if (!res.ok) {
      let message = `导入失败（HTTP ${res.status}）`;
      try {
        const data = await res.json();
        if (data && data.error) message = data.error;
      } catch (err) { /* keep status text */ }
      throw new Error(message);
    }
    return res.json();
  }

  async function handleDrop(dataTransfer) {
    if (isAnyModalOpen()) return;
    if (!ui.ready) {
      showToast('界面正在初始化，请稍候再拖入。', 'info', { duration: 2400 });
      return;
    }
    if (ui.uploading) { showToast('正在导入上一批拖入的图片，请稍候。', 'info'); return; }
    if (ui.actionLock || (ui.state && ui.state.busy)) {
      showToast('压缩进行中，完成后再拖入新的图片。', 'warn');
      return;
    }
    showToast('正在读取拖入的图片…', 'info', { id: 'upload-progress', duration: 0 });
    ui.uploading = true;
    updateInteractivity();
    try {
      const { files, stats } = await collectDropFiles(dataTransfer);
      if (!files.length) {
        dismissToast('upload-progress');
        const reasons = [];
        if (stats.tooLarge > 0) reasons.push(`${stats.tooLarge} 个超过 ${ui.boot.maxUploadMB} MB`);
        const extra = reasons.length ? `（${reasons.join('，')}）` : '';
        showToast(`没有可导入的 JPG / PNG 图片${extra}。`, 'warn', { duration: 5500 });
        return;
      }
      let next = 0, done = 0, added = 0, failed = 0;
      let firstError = '';
      const total = files.length;
      showToast(`正在导入拖入的图片 0 / ${total}`, 'info', { id: 'upload-progress', duration: 0 });
      const worker = async () => {
        while (true) {
          const index = next;
          next += 1;
          if (index >= total) return;
          const { file, rel } = files[index];
          try {
            await uploadOne(file, rel);
            added += 1;
          } catch (err) {
            failed += 1;
            if (!firstError) firstError = errorText(err);
          }
          done += 1;
          showToast(`正在导入拖入的图片 ${done} / ${total}`, 'info', { id: 'upload-progress', duration: 0 });
        }
      };
      await Promise.all(Array.from({ length: Math.min(3, total) }, () => worker()));
      dismissToast('upload-progress');
      hideBanner();
      await refreshState();
      let message = `已导入 ${added} 张拖入的图片`;
      if (failed > 0) message += `，${failed} 张失败` + (firstError ? `（${firstError}）` : '');
      if (stats.skipped > 0) message += `，跳过 ${stats.skipped} 个条目`;
      showToast(message, failed > 0 || stats.tooLarge > 0 ? 'warn' : 'success', { duration: failed > 0 ? 6500 : 4300 });
    } catch (err) {
      dismissToast('upload-progress');
      showToast(`读取拖入内容失败：${errorText(err)}`, 'error');
    } finally {
      ui.uploading = false;
      updateInteractivity();
      await refreshStateSafe();
    }
  }

  function onDragEnter(event) {
    if (!dragHasFiles(event)) return;
    event.preventDefault();
    if (isAnyModalOpen()) return;
    ui.dragDepth += 1;
    showDropOverlay(ui.uploading || ui.actionLock || (ui.state && ui.state.busy));
  }

  function onDragOver(event) {
    if (!dragHasFiles(event)) return;
    event.preventDefault();
    if (event.dataTransfer) event.dataTransfer.dropEffect = (ui.uploading || ui.actionLock || (ui.state && ui.state.busy)) ? 'none' : 'copy';
  }

  function onDragLeave() {
    ui.dragDepth = Math.max(0, ui.dragDepth - 1);
    if (ui.dragDepth === 0) dom.dropOverlay.hidden = true;
  }

  function onDrop(event) {
    if (!dragHasFiles(event)) return;
    event.preventDefault();
    event.stopPropagation();
    const wasVisible = !dom.dropOverlay.hidden;
    hideDropOverlay();
    if (wasVisible || !isAnyModalOpen()) handleDrop(event.dataTransfer);
  }

  // ---------- about + keyboard ----------
  function focusableIn(modal) {
    const nodes = modal.querySelectorAll('button:not([disabled]):not([hidden]), input:not([disabled]):not([hidden]), [tabindex]:not([tabindex="-1"])');
    return Array.from(nodes).filter((n) => n.offsetParent !== null);
  }

  function trapFocus(event) {
    let modal = null;
    if (!dom.previewModal.hidden) modal = dom.previewModal.querySelector('.preview-modal');
    else if (!dom.aboutModal.hidden) modal = dom.aboutModal.querySelector('.about-modal');
    if (!modal) return;
    const nodes = focusableIn(modal);
    if (!nodes.length) { event.preventDefault(); return; }
    const first = nodes[0], last = nodes[nodes.length - 1];
    const active = document.activeElement;
    if (event.shiftKey) {
      if (active === first || !modal.contains(active)) { event.preventDefault(); last.focus(); }
    } else if (active === last || !modal.contains(active)) {
      event.preventDefault();
      first.focus();
    }
  }

  // ---------- init + events ----------
  async function init() {
    if (typeof window.psBootstrap !== 'function' || typeof window.psState !== 'function' || typeof window.psInvoke !== 'function') {
      showFatal('无法连接本地压缩引擎。请通过 PicSqueeze.exe 打开本界面，然后重试。');
      return;
    }
    try {
      const boot = await window.psBootstrap();
      ui.boot = boot;
      ui.settings.quality = boot.quality || 82;
      ui.settings.pngMode = boot.pngMode || 'balanced';
      ui.settings.pngToJpeg = !!boot.pngToJpeg;
      applyBootstrapControls();
      applyState(boot.state);
      await refreshState();
      ui.ready = true;
      document.documentElement.dataset.psReady = '1';
      schedulePoll(600);
    } catch (err) {
      showFatal(`启动失败：${errorText(err)}`);
    }
  }

  function showFatal(message) {
    const back = document.createElement('div');
    back.className = 'modal-backdrop';
    const box = document.createElement('div');
    box.className = 'about-modal';
    box.style.padding = '24px';
    const h = document.createElement('h2');
    h.textContent = 'PicSqueeze 无法继续';
    h.style.margin = '0 0 10px';
    h.style.fontSize = '18px';
    const p = document.createElement('p');
    p.textContent = message;
    p.style.margin = '0';
    p.style.color = 'var(--muted)';
    p.style.lineHeight = '1.75';
    box.append(h, p);
    back.appendChild(box);
    document.body.appendChild(back);
  }

  dom.addFilesTop.addEventListener('click', addFilesAction);
  dom.emptyAddFiles.addEventListener('click', addFilesAction);
  dom.addMoreBtn.addEventListener('click', addFilesAction);
  dom.addFolderTop.addEventListener('click', addFolderAction);
  dom.emptyAddFolder.addEventListener('click', addFolderAction);
  dom.clearBtn.addEventListener('click', clearTasks);
  dom.outputDirBtn.addEventListener('click', chooseOutputDir);
  dom.startBtn.addEventListener('click', startCompression);
  dom.cancelBtn.addEventListener('click', cancelCompression);
  dom.openOutputDirBtn.addEventListener('click', openOutputDir);
  dom.completionPreviewBtn.addEventListener('click', () => {
    const id = dom.completionBanner.dataset.previewId;
    if (id) openPreview(id);
  });

  dom.qualityRange.addEventListener('input', (event) => setQuality(event.target.value));
  dom.pngModeGroup.addEventListener('click', (event) => {
    const btn = event.target.closest('.seg-btn');
    if (!btn) return;
    setPngMode(btn.dataset.mode);
  });
  dom.pngToJpegToggle.addEventListener('change', (event) => {
    ui.settings.pngToJpeg = !!event.target.checked;
    updateSettingsSummary();
  });
  dom.previewQualityRange.addEventListener('input', (event) => {
    setQuality(event.target.value);
    const task = currentTask();
    if (task && !dom.liveParamsBar.hidden) scheduleLivePreview(task, 180);
  });
  dom.previewPngToJpeg.addEventListener('change', (event) => {
    ui.settings.pngToJpeg = !!event.target.checked;
    updateSettingsSummary();
    const task = currentTask();
    if (task && !dom.liveParamsBar.hidden) scheduleLivePreview(task, 0);
  });

  dom.aboutBtn.addEventListener('click', openAbout);
  dom.aboutCloseBtn.addEventListener('click', closeAbout);
  dom.aboutModal.addEventListener('mousedown', (event) => { if (event.target === dom.aboutModal) closeAbout(); });

  dom.previewCloseBtn.addEventListener('click', closePreview);
  dom.previewDoneBtn.addEventListener('click', closePreview);
  dom.previewModal.addEventListener('mousedown', (event) => { if (event.target === dom.previewModal) closePreview(); });
  dom.previewOpenFolderBtn.addEventListener('click', () => {
    const task = currentTask();
    if (task && task.status === 'done' && task.outputPath) openTaskOutput(task.id);
  });
  dom.viewModeGroup.addEventListener('click', (event) => {
    const btn = event.target.closest('.seg-btn');
    if (!btn) return;
    setViewMode(btn.dataset.view);
  });
  dom.zoomOutBtn.addEventListener('click', () => zoomStep(-10));
  dom.zoomInBtn.addEventListener('click', () => zoomStep(10));
  dom.zoomRange.addEventListener('input', (event) => setManualZoom(event.target.value));
  dom.zoomFitBtn.addEventListener('click', fitZoom);

  document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') {
      if (!dom.previewModal.hidden) { event.preventDefault(); closePreview(); }
      else if (!dom.aboutModal.hidden) { event.preventDefault(); closeAbout(); }
      else if (!dom.dropOverlay.hidden) { hideDropOverlay(); }
    } else if (event.key === 'Tab') {
      trapFocus(event);
    } else if (!dom.previewModal.hidden && !event.altKey && (event.key === '+' || event.key === '=')) {
      event.preventDefault();
      zoomStep(10);
    } else if (!dom.previewModal.hidden && !event.altKey && (event.key === '-' || event.key === '_')) {
      event.preventDefault();
      zoomStep(-10);
    } else if (!dom.previewModal.hidden && !event.altKey && event.key === '0') {
      event.preventDefault();
      fitZoom();
    } else if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === 'o') {
      if (dom.previewModal.hidden && dom.aboutModal.hidden && !ui.uploading && !ui.actionLock) {
        event.preventDefault();
        addFilesAction();
      }
    }
  });

  window.addEventListener('dragenter', onDragEnter);
  window.addEventListener('dragover', onDragOver);
  window.addEventListener('dragleave', onDragLeave);
  window.addEventListener('drop', onDrop, true);

  let resizeTimer = null;
  window.addEventListener('resize', () => {
    if (dom.previewModal.hidden) return;
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(applyPreviewLayout, 80);
  });

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init, { once: true });
  else init();
})());
