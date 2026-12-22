(() => {
  'use strict';

  const ONE_MIB = 1024 * 1024;
  const ONE_GIB = 1024 * 1024 * 1024;
  const FOUR_GIB = 4 * ONE_GIB;
  const ONE_TIB = 1024 * ONE_GIB;

  const ROLE_COLORS = {
    windows_active: '#0067C0',
    windows_other: '#2B88D8',
    linux: '#D9531E',
    efi: '#0E7490',
    msr: '#64748B',
    winre: '#526071',
    data: '#0F766E',
    swap: '#475569',
    none: '#64748B',
  };

  const ROLE_LABELS = {
    windows_active: 'Windows (Ativo)',
    windows_other: 'Windows',
    linux: 'Linux',
    efi: 'Sistema EFI',
    msr: 'Reservada MS (MSR)',
    winre: 'Recuperação (WinRE)',
    data: 'Dados',
    swap: 'Linux Swap',
    none: 'Sem função definida',
  };

  const FS_LABELS = {
    ntfs: 'NTFS',
    fat32: 'FAT32',
    exfat: 'exFAT',
    ext2: 'ext2',
    ext3: 'ext3',
    ext4: 'ext4',
    btrfs: 'Btrfs',
    xfs: 'XFS',
    linux_swap: 'swap',
    bitlocker: 'BitLocker',
    luks: 'LUKS',
    refs: 'ReFS',
    unallocated: 'Não alocado',
    unknown: 'RAW / Reservado',
  };

  const OP_LABELS = {
    shrink: 'Diminuir',
    move: 'Mover',
    extend: 'Expandir',
    trim_gap: 'TRIM',
  };

  const state = {
    token: new URLSearchParams(window.location.search).get('token') || '',
    status: null,
    mode: 'physical',
    disks: [],
    activeDiskId: '',
    activeTab: 'transfer',
    selectedPartitionId: '',
    currentPlan: null,
    auditVisible: false,
    auditCache: null,
    planTimer: null,
    eventSource: null,
    busy: false,
    toastTimer: null,
    preosStatus: null,
    modalAction: 'apply', // 'apply' | 'preos'
    view: 'disks',
    selectedGap: null, // start_lba of the selected unallocated space
  };

  const el = (id) => document.getElementById(id);

  function diskUsesMiB(disk) {
    return Boolean(disk && disk.size_bytes > 0 && disk.size_bytes < FOUR_GIB);
  }

  function unitBytes(disk) {
    return diskUsesMiB(disk) ? ONE_MIB : ONE_GIB;
  }

  function unitName(disk) {
    return diskUsesMiB(disk) ? 'MiB' : 'GiB';
  }

  function num(value, digits) {
    const s = value.toFixed(digits);
    return window.I18N.language() === 'en' ? s : s.replace('.', ',');
  }

  function formatBytes(bytes) {
    if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
    if (bytes >= ONE_TIB) return `${num(bytes / ONE_TIB, 2)} TiB`;
    if (bytes >= ONE_GIB) return `${num(bytes / ONE_GIB, bytes % ONE_GIB === 0 ? 0 : 1)} GiB`;
    if (bytes >= ONE_MIB) return `${num(bytes / ONE_MIB, bytes % ONE_MIB === 0 ? 0 : 1)} MiB`;
    if (bytes >= 1024) return `${num(bytes / 1024, 1)} KiB`;
    return `${Math.round(bytes)} B`;
  }

  function formatDuration(sec) {
    if (!Number.isFinite(sec) || sec <= 0) return '0 s';
    if (sec < 60) return `${num(sec, sec < 10 ? 1 : 0)} s`;
    const mins = Math.floor(sec / 60);
    const rem = Math.round(sec % 60);
    if (mins >= 60) return `${Math.floor(mins / 60)} h ${mins % 60} min`;
    return `${mins} min ${rem} s`;
  }

  function partDisplayName(p) {
    if (!p) return 'Partição';
    if (p.drive_letter && p.label) return `${p.label} (${p.drive_letter})`;
    if (p.drive_letter) return p.drive_letter;
    if (p.label) return p.label;
    if (p.gpt_name) return p.gpt_name;
    if (p.os_name) return p.os_name;
    return `Partição ${p.index}`;
  }

  function activeDisk() {
    return state.disks.find((d) => d.id === state.activeDiskId) || state.disks[0] || null;
  }

  function topLevelPartitions(disk) {
    if (!disk || !Array.isArray(disk.partitions)) return [];
    return disk.partitions
      .filter((p) => !p.is_logical && p.end_lba >= p.start_lba)
      .slice()
      .sort((a, b) => (a.start_lba === b.start_lba ? a.end_lba - b.end_lba : a.start_lba - b.start_lba));
  }

  function mediaBadgeInfo(disk) {
    if (disk.media_type === 'nvme_ssd' || disk.bus_type === 'nvme') {
      return { text: 'NVMe SSD', cls: 'media-nvme' };
    }
    if (disk.media_type === 'sata_ssd') {
      return { text: 'SATA SSD', cls: 'media-sata' };
    }
    if (disk.media_type === 'virtual_image') {
      return { text: 'Imagem .img', cls: 'media-image' };
    }
    if (disk.media_type === 'hdd') {
      return { text: 'HDD', cls: '' };
    }
    if (disk.is_ssd) {
      return { text: 'SSD', cls: 'media-sata' };
    }
    return { text: 'Disco', cls: '' };
  }

  function sectorBadgeText(disk) {
    const log = disk.logical_sector_size || 512;
    const phys = disk.physical_sector_size || log;
    if (log === 4096) return '4Kn';
    if (phys === 4096) return '512e/4K';
    return `${log}B`;
  }

  function computeDiskHealth(disk) {
    const parts = topLevelPartitions(disk);
    const misaligned = parts.filter((p) => p.alignment !== 'aligned_1mib');
    const significantGaps = (disk.gaps || []).filter((g) => {
      if (!g.before_partition_id && g.size_bytes < ONE_MIB) return false;
      return g.size_bytes >= ONE_MIB;
    });
    if (misaligned.length > 0) {
      return { level: 'err', text: `Desalinhado (${misaligned.length})` };
    }
    if (significantGaps.length > 1) {
      return { level: 'warn', text: `Fragmentado (${significantGaps.length} lacunas)` };
    }
    return { level: 'ok', text: 'OK · Alinhado 1 MiB' };
  }

  function colorForRole(role) {
    return ROLE_COLORS[role] || ROLE_COLORS.none;
  }

  function clearNode(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  function makeEl(tag, className, text) {
    const n = document.createElement(tag);
    if (className) n.className = className;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  }

  function showToast(msg, kind = 'info') {
    const toast = el('toast');
    toast.textContent = msg;
    toast.className = `toast ${kind === 'error' ? 'error' : kind === 'ok' ? 'ok' : ''}`;
    if (state.toastTimer) window.clearTimeout(state.toastTimer);
    state.toastTimer = window.setTimeout(() => {
      toast.classList.add('hidden');
    }, 3400);
  }

  function showAuthError(msg) {
    const banner = el('auth-banner');
    if (msg) el('auth-banner-text').textContent = msg;
    banner.classList.remove('hidden');
  }

  async function apiFetch(path, options = {}) {
    const headers = Object.assign({}, options.headers || {});
    if (state.token) {
      headers['X-Session-Token'] = state.token;
    }
    if (options.body && !headers['Content-Type']) {
      headers['Content-Type'] = 'application/json';
    }
    const resp = await fetch(path, Object.assign({}, options, { headers }));
    const text = await resp.text();
    let data = null;
    try {
      data = text ? JSON.parse(text) : null;
    } catch (_) {
      data = null;
    }
    if (resp.status === 401) {
      showAuthError(data && data.error ? data.error : 'Feche esta janela e abra o Partition Manual de novo.');
      throw new Error((data && data.error) || 'Não autorizado (401)');
    }
    if (!resp.ok) {
      const msg = (data && data.error) || `Erro HTTP ${resp.status}`;
      const err = new Error(msg);
      err.data = data;
      err.status = resp.status;
      throw err;
    }
    return data;
  }

  function updateHeader() {
    const st = state.status;
    if (!st) return;

    state.mode = st.mode || state.mode;
    const badge = el('mode-badge');
    badge.className = 'mode-badge';
    if (state.mode === 'image') {
      badge.classList.add('mode-image');
      badge.textContent = 'Arquivo de imagem';
    } else {
      badge.classList.add('mode-physical');
      badge.textContent = 'Discos do computador';
    }
    badge.classList.toggle('hidden', state.mode !== 'image');

    const adminEl = el('admin-status');
    if (state.mode === 'image' || state.mode === 'unsupported') {
      adminEl.textContent = '';
    } else {
      adminEl.textContent = st.is_admin ? 'Administrador' : 'Sem permissão de administrador';
    }

    el('btn-refresh-disks').classList.toggle('hidden', state.mode !== 'physical');

    const gate = el('gate-panel');
    const btnElevate = el('btn-elevate');
    btnElevate.classList.add('hidden');
    if (state.mode === 'needs_admin') {
      el('gate-title').textContent = 'É preciso abrir como administrador';
      el('gate-text').textContent =
        'O Partition Manual precisa de permissão de administrador para ler e alterar as partições dos seus discos. ' +
        'Clique no botão abaixo e aceite o aviso do Windows (UAC). O programa abrirá de novo em uma nova janela.';
      btnElevate.classList.remove('hidden');
      gate.classList.remove('hidden');
    } else if (state.mode === 'unsupported') {
      el('gate-title').textContent = 'Este programa só funciona no Windows';
      el('gate-text').textContent =
        `O Partition Manual altera discos usando as APIs do Windows e não pode ser usado em ${st.os || 'este sistema'}.`;
      gate.classList.remove('hidden');
    } else {
      gate.classList.add('hidden');
    }

    const errEl = el('physical-error');
    if (st.physical_error) {
      errEl.textContent = st.physical_error;
      errEl.classList.remove('hidden');
    } else {
      errEl.classList.add('hidden');
    }

    const rec = (st.recoveries || [])[0];
    if (rec) {
      const recDisk = state.disks.find((d) => d.id === rec.disk_id);
      el('recovery-text').textContent =
        `A partição ${rec.partition} (${(recDisk && recDisk.model) || rec.disk_id}) parou em ${rec.percent.toFixed(0)}% e fica inacessível até a movimentação terminar. Não formate, mesmo que o Windows peça. Clique em "Continuar movimentação" para terminar de onde parou.`;
    }
    el('recovery-banner').classList.toggle('hidden', !rec || state.busy);

    const hasDisks = state.disks.length > 0;
    el('workspace').classList.toggle('hidden', !hasDisks && state.mode !== 'physical');

    const imgBar = el('image-path-bar');
    if (state.mode === 'image' && st.image_path) {
      el('image-path-value').textContent = st.image_path;
      imgBar.classList.remove('hidden');
    } else {
      imgBar.classList.add('hidden');
    }

    el('env-summary').textContent = `Partition Manual ${st.version || 'dev'}`;
    el('admin-status').classList.toggle('hidden', Boolean(st.is_admin));
  }

  function renderDiskSelector() {
    const container = el('disk-selector');
    clearNode(container);

    if (!state.disks.length) {
      container.appendChild(makeEl('div', 'card', state.status && state.status.physical_error ? 'Não foi possível ler os discos. Veja o erro acima e clique em "Atualizar discos".' : 'Nenhum disco encontrado.'));
      return;
    }

    for (const d of state.disks) {
      const btn = makeEl('button', `disk-card${d.id === state.activeDiskId ? ' selected' : ''}`);
      btn.type = 'button';
      btn.setAttribute('role', 'listitem');
      btn.addEventListener('click', () => {
        if (state.activeDiskId === d.id) return;
        state.activeDiskId = d.id;
        state.selectedPartitionId = '';
        state.currentPlan = null;
        renderAll(true);
      });

      const top = makeEl('div', 'disk-card-top');
      top.appendChild(makeEl('span', 'disk-model', d.model || `Disco ${d.disk_number}`));
      top.appendChild(makeEl('span', 'disk-capacity mono', formatBytes(d.size_bytes)));
      btn.appendChild(top);

      const badges = makeEl('div', 'disk-badges');
      const media = mediaBadgeInfo(d);
      badges.appendChild(makeEl('span', `meta-badge ${media.cls}`, media.text));
      if (d.trim_supported) {
        badges.appendChild(makeEl('span', 'meta-badge trim-on', 'TRIM'));
      } else {
        badges.appendChild(makeEl('span', 'meta-badge', 'Sem TRIM'));
      }
      badges.appendChild(makeEl('span', 'meta-badge mono', sectorBadgeText(d)));
      badges.appendChild(makeEl('span', 'meta-badge', d.table_type === 'unknown' ? 'Não inicializado' : (d.table_type || 'gpt').toUpperCase()));
      btn.appendChild(badges);

      const health = computeDiskHealth(d);
      const hRow = makeEl('div', 'disk-health-row');
      hRow.appendChild(makeEl('span', `health-dot ${health.level}`));
      hRow.appendChild(makeEl('span', '', health.text));
      btn.appendChild(hRow);

      container.appendChild(btn);
    }
  }

  function buildSegments(disk) {
    const segs = [];
    const parts = topLevelPartitions(disk);
    const gaps = (disk.gaps || []).filter((g) => {
      if (g.end_lba < g.start_lba) return false;
      // Hide tiny pre-first-partition GPT header alignment slack so map stays clean.
      if (!g.before_partition_id && g.size_bytes < ONE_MIB) return false;
      return g.size_bytes > 0;
    });

    for (const p of parts) {
      segs.push({ kind: 'partition', start: p.start_lba, size: p.size_bytes, data: p });
    }
    for (const g of gaps) {
      segs.push({ kind: 'gap', start: g.start_lba, size: g.size_bytes, data: g });
    }
    segs.sort((a, b) => a.start - b.start);

    // Proportional widths with sensible minimum floors so EFI/MSR/WinRE remain clickable.
    if (segs.length === 0) return [];
    const minPcts = segs.map((s) => (s.kind === 'partition' ? 5.2 : 3.2));
    const minSum = minPcts.reduce((acc, v) => acc + v, 0);
    const totalSize = segs.reduce((acc, s) => acc + s.size, 0) || 1;

    if (minSum >= 96) {
      const equal = 100 / segs.length;
      return segs.map((s) => Object.assign({}, s, { widthPct: equal }));
    }

    const remaining = 100 - minSum;
    const widths = segs.map((s, i) => minPcts[i] + (s.size / totalSize) * remaining);
    return segs.map((s, i) => Object.assign({}, s, { widthPct: widths[i] }));
  }

  function makeClickable(node, action) {
    node.setAttribute('role', 'button');
    node.setAttribute('tabindex', '0');
    node.addEventListener('click', action);
    node.addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter' || ev.key === ' ') {
        ev.preventDefault();
        action();
      }
    });
  }

  function renderDiskMap(container, disk, opts = {}) {
    clearNode(container);
    if (!disk) return;

    const segs = buildSegments(disk);
    if (!segs.length) {
      container.appendChild(makeEl('div', 'empty-cell', disk.table_type !== 'gpt' && disk.table_type !== 'mbr'
        ? 'Disco sem tabela de partições. Selecione-o e clique em "Inicializar disco".'
        : disk.layout_error
        ? `Não foi possível ler as partições deste disco: ${disk.layout_error}`
        : 'Nenhuma partição encontrada.'));
      return;
    }

    const compact = Boolean(opts.compact);
    const changeMap = opts.changeMap || null;
    const interactive = Boolean(opts.interactive);
    const onPartition = opts.onPartition || onPartitionClicked;

    for (const seg of segs) {
      if (seg.kind === 'gap') {
        const g = seg.data;
        const div = makeEl('div', 'map-seg unallocated');
        div.style.flexGrow = String(seg.widthPct.toFixed(3));
        div.style.flexBasis = '0';
        const body = makeEl('div', 'map-seg-body');
        body.appendChild(makeEl('span', 'map-seg-label', seg.widthPct > 8 ? 'Não alocado' : 'Livre'));
        if (!compact || seg.widthPct > 9) {
          body.appendChild(makeEl('span', 'map-seg-meta', formatBytes(g.size_bytes)));
        }
        div.appendChild(body);
        attachTooltip(div, {
          title: 'Espaço não alocado',
          rows: [
            ['Tamanho', formatBytes(g.size_bytes)],
            ['LBA', `${g.start_lba} – ${g.end_lba}`],
          ],
        });
        if (opts.onGap) {
          div.classList.add('clickable');
          if (state.selectedGap === g.start_lba && state.activeDiskId === disk.id) div.classList.add('selected');
          makeClickable(div, () => opts.onGap(g));
        }
        container.appendChild(div);
        continue;
      }

      const p = seg.data;
      const color = colorForRole(p.os_role);
      const changeTag = changeMap && changeMap[p.id];
      const cls = ['map-seg'];
      if (interactive && p.id === state.selectedPartitionId && disk.id === state.activeDiskId) cls.push('selected');
      if (changeTag) cls.push('changed');

      const btn = makeEl('div', cls.join(' '));
      btn.style.flexGrow = String(seg.widthPct.toFixed(3));
      btn.style.flexBasis = '0';
      btn.style.setProperty('--seg-color', color);
      if (interactive) {
        makeClickable(btn, () => onPartition(p));
      }

      btn.appendChild(makeEl('div', 'map-seg-header'));

      const body = makeEl('div', 'map-seg-body');
      const shortName = p.drive_letter ? `${p.label || 'Volume'} (${p.drive_letter})` : (p.label || partDisplayName(p));
      const label = makeEl('span', 'map-seg-label', shortName);
      if (p.label || p.gpt_name) label.dataset.raw = '1';
      body.appendChild(label);
      if (!compact || seg.widthPct > 7) {
        const fsName = FS_LABELS[p.filesystem] || p.filesystem || '';
        const meta = seg.widthPct > 12 && fsName
          ? `${formatBytes(p.size_bytes)} · ${fsName}`
          : formatBytes(p.size_bytes);
        body.appendChild(makeEl('span', 'map-seg-meta', meta));
      }
      btn.appendChild(body);

      if (changeTag && seg.widthPct > 7.5) {
        btn.appendChild(makeEl('span', 'map-seg-change-tag', changeTag));
      }

      if (!compact || seg.widthPct > 6.5) {
        const usage = makeEl('div', 'map-seg-usage');
        const track = makeEl('div', 'usage-track');
        const fill = makeEl('div', 'usage-fill');
        const ratio = p.used_known && p.size_bytes > 0
          ? Math.min(100, Math.max(0, (p.used_bytes / p.size_bytes) * 100))
          : 0;
        fill.style.width = `${ratio.toFixed(1)}%`;
        track.appendChild(fill);
        usage.appendChild(track);
        btn.appendChild(usage);
      }

      const alignText = p.alignment === 'aligned_1mib'
        ? 'Alinhada (1 MiB)'
        : p.alignment === 'aligned_4k'
          ? 'Apenas 4 KiB'
          : 'Desalinhada';
      const rows = [
        ['Sistema de arquivos', FS_LABELS[p.filesystem] || p.filesystem],
        ['Tamanho', formatBytes(p.size_bytes)],
        ['Usado / Livre', p.used_known ? `${formatBytes(p.used_bytes)} / ${formatBytes(p.free_bytes)}` : 'Desconhecido'],
        ['LBA', `${p.start_lba} – ${p.end_lba}`],
        ['Alinhamento', alignText],
        ...(p.is_active_os ? [['Windows', 'em uso agora']] : []),
      ];
      attachTooltip(btn, { title: partDisplayName(p), rows });

      container.appendChild(btn);
    }
  }

  function renderLegend(disk) {
    const target = el('current-disk-legend');
    clearNode(target);
    const seen = new Set();
    for (const p of topLevelPartitions(disk)) {
      if (!seen.has(p.os_role)) {
        seen.add(p.os_role);
        const item = makeEl('span', 'legend-item');
        const sw = makeEl('span', 'legend-swatch');
        sw.style.backgroundColor = colorForRole(p.os_role);
        item.appendChild(sw);
        item.appendChild(document.createTextNode(ROLE_LABELS[p.os_role] || p.os_role));
        target.appendChild(item);
      }
    }
    const freeItem = makeEl('span', 'legend-item');
    freeItem.appendChild(makeEl('span', 'legend-swatch unallocated'));
    freeItem.appendChild(document.createTextNode('Não alocado'));
    target.appendChild(freeItem);
  }

  function renderCurrentMap() {
    const disk = activeDisk();
    if (!disk) return;

    const health = computeDiskHealth(disk);
    const healthBox = el('current-disk-health');
    healthBox.className = `health-summary ${health.level}`;
    clearNode(healthBox);
    healthBox.appendChild(makeEl('span', `health-dot ${health.level}`));
    healthBox.appendChild(document.createTextNode(health.text));

    el('current-disk-subtitle').textContent =
      `${disk.model} · ${formatBytes(disk.size_bytes)} · Setores ${disk.logical_sector_size}/${disk.physical_sector_size} B · Clique em uma partição para selecioná-la.`;

    renderDiskMap(el('current-disk-map'), disk, { interactive: true });
    renderLegend(disk);
  }

  function attachTooltip(target, info) {
    const tip = el('disk-tooltip');
    const move = (ev) => {
      const pad = 14;
      let left = ev.clientX + pad;
      let top = ev.clientY + pad;
      const rect = tip.getBoundingClientRect();
      if (left + rect.width > window.innerWidth - 10) {
        left = ev.clientX - rect.width - pad;
      }
      if (top + rect.height > window.innerHeight - 10) {
        top = ev.clientY - rect.height - pad;
      }
      tip.style.left = `${Math.max(8, left)}px`;
      tip.style.top = `${Math.max(8, top)}px`;
    };
    target.addEventListener('mouseenter', (ev) => {
      clearNode(tip);
      tip.appendChild(makeEl('strong', '', info.title));
      for (const [k, v] of info.rows) {
        const row = makeEl('div', 'tooltip-row');
        row.appendChild(makeEl('span', '', k));
        row.appendChild(makeEl('span', '', v));
        tip.appendChild(row);
      }
      tip.classList.remove('hidden');
      move(ev);
    });
    target.addEventListener('mousemove', move);
    target.addEventListener('mouseleave', () => {
      tip.classList.add('hidden');
    });
  }

  function onPartitionClicked(p) {
    state.selectedPartitionId = p.id;
    renderCurrentMap();

    if (state.activeTab === 'resize') {
      const sel = el('resize-partition');
      if (Array.from(sel.options).some((o) => o.value === p.id)) {
        sel.value = p.id;
        syncResizeControls(true);
        schedulePlan();
      }
    } else if (state.activeTab === 'transfer') {
      const src = el('transfer-source');
      const dst = el('transfer-target');
      if (Array.from(src.options).some((o) => o.value === p.id) && p.id !== dst.value) {
        src.value = p.id;
        syncTransferBounds(true);
        schedulePlan();
      }
    } else if (state.activeTab === 'compact') {
      const cSel = el('compact-after');
      if (Array.from(cSel.options).some((o) => o.value === p.id)) {
        cSel.value = p.id;
      }
    }
  }

  function populateWorkbenchSelectors(applySmartDefaults) {
    const disk = activeDisk();
    if (!disk) return;
    const parts = topLevelPartitions(disk);
    const uName = unitName(disk);

    el('transfer-unit-label').textContent = uName;
    el('resize-unit-label').textContent = uName;
    el('move-unit-label').textContent = uName;

    const srcSel = el('transfer-source');
    const dstSel = el('transfer-target');
    const rszSel = el('resize-partition');
    const movSel = el('move-partition');
    const cmpSel = el('compact-after');

    const prevSrc = srcSel.value;
    const prevDst = dstSel.value;
    const prevRsz = rszSel.value;
    const prevMov = movSel.value;
    const prevCmp = cmpSel.value;

    clearNode(srcSel);
    clearNode(dstSel);
    clearNode(rszSel);
    clearNode(movSel);
    clearNode(cmpSel);
    cmpSel.appendChild(new Option('Otimizar automaticamente (menor cópia de dados)', ''));

    // Only partitions a person would actually want to grow or shrink.
    // EFI, MSR, recovery and swap stay out of the transfer/resize pickers (the planner still
    // moves them when needed). The Move tab allows picking any partition for full disk control.
    const userParts = parts.filter(isUserPartition);
    const pickable = userParts.length ? userParts : parts;
    for (const p of pickable) {
      const label = `${partDisplayName(p)} — ${formatBytes(p.size_bytes)}`;
      srcSel.appendChild(new Option(label, p.id));
      dstSel.appendChild(new Option(label, p.id));
      rszSel.appendChild(new Option(label, p.id));
    }
    for (const p of parts) {
      const label = `${partDisplayName(p)} — ${formatBytes(p.size_bytes)}`;
      movSel.appendChild(new Option(label, p.id));
      cmpSel.appendChild(new Option(`Após ${partDisplayName(p)}`, p.id));
    }

    const byId = (id) => pickable.find((p) => p.id === id);
    const anyById = (id) => parts.find((p) => p.id === id);

    if (applySmartDefaults || !byId(prevSrc) || !byId(prevDst) || prevSrc === prevDst) {
      const bySizeDesc = pickable.slice().sort((a, b) => b.size_bytes - a.size_bytes);
      const srcPick = pickable.find((p) => p.is_active_os) || bySizeDesc[0] || null;
      const others = pickable.filter((p) => !srcPick || p.id !== srcPick.id);
      const dstPick =
        others.find((p) => p.os_role === 'linux') ||
        others.find((p) => p.os_role === 'windows_other') ||
        others.find((p) => p.os_role === 'data') ||
        others[0] || null;
      if (srcPick) srcSel.value = srcPick.id;
      if (dstPick) dstSel.value = dstPick.id;
    } else {
      srcSel.value = prevSrc;
      dstSel.value = prevDst;
    }

    if (applySmartDefaults || !byId(prevRsz)) {
      const rszPick = byId(srcSel.value) || pickable[0];
      if (rszPick) rszSel.value = rszPick.id;
    } else {
      rszSel.value = prevRsz;
    }

    if (applySmartDefaults || !anyById(prevMov)) {
      const movPick = byId(srcSel.value) || pickable[0] || parts[0];
      if (movPick) movSel.value = movPick.id;
    } else {
      movSel.value = prevMov;
    }

    if (!applySmartDefaults && prevCmp && anyById(prevCmp)) {
      cmpSel.value = prevCmp;
    }

    syncTransferBounds(applySmartDefaults);
    syncResizeControls(applySmartDefaults);
    syncMoveControls(applySmartDefaults);
  }

  function isUserPartition(p) {
    const role = p.os_role || 'none';
    if (role === 'efi' || role === 'msr' || role === 'winre' || role === 'swap') return false;
    if (role === 'none') {
      const fs = p.filesystem || 'unknown';
      return fs !== 'unknown' && fs !== 'unallocated' && fs !== 'linux_swap';
    }
    return true;
  }

  function safeMinBytesForPartition(p) {
    if (p.min_size_bytes && p.min_size_bytes > 0) return p.min_size_bytes;
    if (p.used_known && p.used_bytes > 0) return Math.min(p.size_bytes, p.used_bytes + Math.round(p.used_bytes * 0.05));
    return 0;
  }

  function syncTransferBounds(resetAmount) {
    const disk = activeDisk();
    if (!disk) return;
    const parts = topLevelPartitions(disk);
    const src = parts.find((p) => p.id === el('transfer-source').value);
    const dst = parts.find((p) => p.id === el('transfer-target').value);
    const uBytes = unitBytes(disk);
    const uName = unitName(disk);
    const useFree = el('transfer-use-free').checked;

    const freeTotal = (disk.gaps || []).reduce((acc, g) => acc + (g.size_bytes >= ONE_MIB ? g.size_bytes : 0), 0);
    const srcAvail = src ? Math.max(0, src.size_bytes - safeMinBytesForPartition(src)) : 0;
    const maxBytes = srcAvail + (useFree ? freeTotal : 0);
    const maxUnits = Math.max(1, Math.floor(maxBytes / uBytes));

    const slider = el('transfer-slider');
    const num = el('transfer-amount-gb');
    slider.min = '1';
    slider.max = String(maxUnits);
    num.min = '1';
    num.max = String(maxUnits);

    let val = parseInt(num.value, 10);
    if (resetAmount || !Number.isFinite(val) || val < 1) {
      val = Math.max(1, diskUsesMiB(disk) ? Math.min(4, maxUnits) : Math.min(20, maxUnits));
    } else if (val > maxUnits) {
      val = maxUnits;
    }

    slider.value = String(val);
    num.value = String(val);

    el('transfer-min-label').textContent = `1 ${uName}`;
    el('transfer-max-label').textContent = `${maxUnits} ${uName}`;

    el('transfer-source-hint').textContent = src
      ? `Atual: ${formatBytes(src.size_bytes)} · Mínimo seguro: ${formatBytes(safeMinBytesForPartition(src))} · Disponível: ${formatBytes(srcAvail)}`
      : '';
    el('transfer-target-hint').textContent = dst
      ? `Atual: ${formatBytes(dst.size_bytes)} · Livre interno: ${dst.used_known ? formatBytes(dst.free_bytes) : 'Desconhecido'}`
      : '';

    const presetsEl = el('transfer-presets');
    clearNode(presetsEl);
    const presetValues = diskUsesMiB(disk) ? [2, 4, 6, 8] : [10, 20, 40, 80];
    for (const pv of presetValues) {
      if (pv > maxUnits) continue;
      const b = makeEl('button', 'preset-btn', `+${pv} ${uName}`);
      b.type = 'button';
      b.addEventListener('click', () => {
        el('transfer-slider').value = String(pv);
        el('transfer-amount-gb').value = String(pv);
        schedulePlan();
      });
      presetsEl.appendChild(b);
    }
  }

  function syncResizeControls(resetValue) {
    const disk = activeDisk();
    if (!disk) return;
    const parts = topLevelPartitions(disk);
    const p = parts.find((x) => x.id === el('resize-partition').value);
    if (!p) return;

    const uBytes = unitBytes(disk);
    const uName = unitName(disk);
    const minBytes = Math.max(uBytes, safeMinBytesForPartition(p));
    const freeTotal = (disk.gaps || []).reduce((acc, g) => acc + (g.size_bytes >= ONE_MIB ? g.size_bytes : 0), 0);
    const maxBytes = p.size_bytes + freeTotal;

    const minUnits = Math.max(1, Math.ceil(minBytes / uBytes));
    const maxUnits = Math.max(minUnits, Math.floor(maxBytes / uBytes));
    const curUnits = Math.min(maxUnits, Math.max(minUnits, Math.round(p.size_bytes / uBytes)));

    const slider = el('resize-slider');
    const num = el('resize-size-input');
    slider.min = String(minUnits);
    slider.max = String(maxUnits);
    num.min = String(minUnits);
    num.max = String(maxUnits);

    let val = parseInt(num.value, 10);
    if (resetValue || !Number.isFinite(val) || val < minUnits || val > maxUnits) {
      val = curUnits;
    }
    slider.value = String(val);
    num.value = String(val);

    el('resize-min-label').textContent = `Mínimo: ${minUnits} ${uName}`;
    el('resize-max-label').textContent = `Máximo: ${maxUnits} ${uName}`;
    el('resize-partition-hint').textContent =
      `Tamanho atual: ${formatBytes(p.size_bytes)} · Usado: ${p.used_known ? formatBytes(p.used_bytes) : 'Desconhecido'} · Livre no disco: ${formatBytes(freeTotal)}`;
  }

  function syncMoveControls(resetValue) {
    const disk = activeDisk();
    if (!disk) return;
    const parts = topLevelPartitions(disk);
    const p = parts.find((x) => x.id === el('move-partition').value);
    if (!p) return;

    const logSize = disk.logical_sector_size || 512;
    const uBytes = unitBytes(disk);
    const uName = unitName(disk);
    const minStartBytes = (disk.first_usable_lba || 0) * logSize;
    const lastUsableBytes = ((disk.last_usable_lba || 0) + 1) * logSize;
    const maxStartBytes = Math.max(minStartBytes, lastUsableBytes - p.size_bytes);

    const minUnits = Math.max(1, Math.ceil(minStartBytes / uBytes));
    const maxUnits = Math.max(minUnits, Math.floor(maxStartBytes / uBytes));
    const curStartBytes = p.start_lba * logSize;
    const curUnits = Math.min(maxUnits, Math.max(minUnits, Math.round(curStartBytes / uBytes)));

    const slider = el('move-slider');
    const num = el('move-start-input');
    slider.min = String(minUnits);
    slider.max = String(maxUnits);
    num.min = String(minUnits);
    num.max = String(maxUnits);

    let val = parseInt(num.value, 10);
    if (resetValue || !Number.isFinite(val) || val < minUnits || val > maxUnits) {
      val = curUnits;
    }
    slider.value = String(val);
    num.value = String(val);

    el('move-min-label').textContent = `Início: ${minUnits} ${uName}`;
    el('move-max-label').textContent = `Máximo: ${maxUnits} ${uName}`;
    el('move-partition-hint').textContent =
      `Posição atual: ${formatBytes(curStartBytes)} (LBA ${p.start_lba}) · Tamanho: ${formatBytes(p.size_bytes)}`;
  }

  function setActiveTab(tab) {
    state.activeTab = tab;
    for (const name of ['transfer', 'resize', 'compact', 'move']) {
      const btn = el(`tab-${name}`);
      const panel = el(`panel-${name}`);
      const active = name === tab;
      btn.classList.toggle('active', active);
      btn.setAttribute('aria-selected', active ? 'true' : 'false');
      panel.classList.toggle('active', active);
    }
    schedulePlan(true);
  }

  function schedulePlan(immediate = false) {
    if (!state.token) return;
    if (state.planTimer) window.clearTimeout(state.planTimer);
    if (immediate) {
      void requestPlan();
      return;
    }
    state.planTimer = window.setTimeout(() => {
      void requestPlan();
    }, 180);
  }

  async function requestPlan() {
    const disk = activeDisk();
    if (!disk || state.busy || state.view !== 'resize') return;

    const uBytes = unitBytes(disk);
    const logSize = disk.logical_sector_size || 512;
    let endpoint = '';
    let body = null;

    if (state.activeTab === 'transfer') {
      const srcId = el('transfer-source').value;
      const dstId = el('transfer-target').value;
      const amt = parseInt(el('transfer-amount-gb').value, 10);
      if (!srcId || !dstId || !Number.isFinite(amt) || amt <= 0) return;
      if (srcId === dstId) {
        renderPlanError('Selecione partições de origem e destino diferentes.');
        return;
      }
      endpoint = '/api/plan/transfer';
      body = {
        disk_id: disk.id,
        source_partition_id: srcId,
        target_partition_id: dstId,
        amount_bytes: amt * uBytes,
        use_existing_free_first: el('transfer-use-free').checked,
        allow_moving_system_partitions: el('transfer-allow-system').checked,
        prefer_online_mode: true,
      };
    } else if (state.activeTab === 'resize') {
      const pid = el('resize-partition').value;
      const sizeUnits = parseInt(el('resize-size-input').value, 10);
      if (!pid || !Number.isFinite(sizeUnits) || sizeUnits <= 0) return;
      endpoint = '/api/plan/resize';
      body = {
        disk_id: disk.id,
        partition_id: pid,
        new_size_bytes: sizeUnits * uBytes,
        allow_moving_system_partitions: el('resize-allow-system').checked,
        prefer_online_mode: true,
      };
    } else if (state.activeTab === 'move') {
      const pid = el('move-partition').value;
      const startUnits = parseInt(el('move-start-input').value, 10);
      if (!pid || !Number.isFinite(startUnits) || startUnits < 0) return;
      endpoint = '/api/plan/move';
      body = {
        disk_id: disk.id,
        partition_id: pid,
        target_start_lba: Math.floor((startUnits * uBytes) / logSize),
        allow_auto_shift_neighbors: el('move-auto-shift').checked,
      };
    } else {
      endpoint = '/api/plan/compact';
      body = {
        disk_id: disk.id,
        keep_free_after_partition_id: el('compact-after').value,
        realign_to_1mib: el('compact-realign').checked,
        allow_moving_system_partitions: el('compact-allow-system').checked,
      };
    }

    try {
      const plan = await apiFetch(endpoint, {
        method: 'POST',
        body: JSON.stringify(body),
      });
      state.currentPlan = plan;
      renderPlan(plan);
      if (state.auditVisible) {
        void loadAudit(false);
      }
    } catch (err) {
      state.currentPlan = null;
      renderPlanError(err.message || 'Não foi possível gerar o plano.');
    }
  }

  function renderPlanError(msg) {
    const errBox = el('plan-error');
    errBox.textContent = msg;
    errBox.classList.remove('hidden');

    el('reorg-banner').classList.add('hidden');
    el('offline-banner').classList.add('hidden');

    const vBadge = el('plan-verified-badge');
    vBadge.className = 'status-pill status-err';
    vBadge.textContent = 'Plano rejeitado';
    el('plan-hash-badge').classList.add('hidden');

    el('btn-export-plan').disabled = true;
    el('btn-apply').disabled = true;
    el('btn-schedule-preos').disabled = true;
    el('btn-schedule-preos').classList.add('hidden');

    const disk = activeDisk();
    if (disk) {
      renderDiskMap(el('map-before'), disk, { compact: true });
      renderDiskMap(el('map-after'), disk, { compact: true });
    }
    el('metric-copy').textContent = '—';
    el('metric-ssd-write').textContent = '—';
    el('metric-trim').textContent = '—';
    el('metric-duration').textContent = '—';
    el('metric-align').textContent = '—';
    const tbody = el('operations-tbody');
    clearNode(tbody);
    const tr = document.createElement('tr');
    const td = makeEl('td', 'empty-cell', 'Ajuste os parâmetros acima para obter um plano válido.');
    td.colSpan = 6;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }

  function renderPlan(plan) {
    el('plan-error').classList.add('hidden');
    el('plan-goal').textContent = plan.goal_summary || 'Plano pronto para revisão.';

    const vBadge = el('plan-verified-badge');
    if (plan.verified) {
      vBadge.className = 'status-pill status-ok';
      vBadge.textContent = 'Plano verificado';
    } else {
      vBadge.className = 'status-pill status-err';
      vBadge.textContent = 'Falha na verificação';
    }

    const hashBadge = el('plan-hash-badge');
    if (plan.plan_hash) {
      hashBadge.textContent = `SHA-256: ${plan.plan_hash.slice(0, 12)}…`;
      hashBadge.title = plan.plan_hash;
      hashBadge.classList.remove('hidden');
    } else {
      hashBadge.classList.add('hidden');
    }

    // Reorganization alert banner
    const reorg = el('reorg-banner');
    const reasonsUl = el('reorg-reasons');
    clearNode(reasonsUl);
    if (plan.diagnosis && plan.diagnosis.reorganization_required) {
      const reasons = plan.diagnosis.blocking_reasons && plan.diagnosis.blocking_reasons.length
        ? plan.diagnosis.blocking_reasons
        : ['Partições intermediárias ou desalinhamento serão reorganizados automaticamente mantendo a ordem relativa.'];
      for (const r of reasons) {
        reasonsUl.appendChild(makeEl('li', '', r));
      }
      reorg.classList.remove('hidden');
    } else {
      reorg.classList.add('hidden');
    }

    // Offline Pre-OS banner
    const offline = el('offline-banner');
    if (plan.execution_mode === 'offline_preos_required') {
      offline.classList.remove('hidden');
    } else {
      offline.classList.add('hidden');
    }

    // Diff tags for Antes vs. Depois maps
    const beforeParts = topLevelPartitions(plan.before_disk);
    const afterParts = topLevelPartitions(plan.after_disk);
    const beforeById = {};
    for (const bp of beforeParts) beforeById[bp.id] = bp;

    const changeMap = {};
    for (const ap of afterParts) {
      const bp = beforeById[ap.id];
      if (!bp) continue;
      const moved = ap.start_lba !== bp.start_lba;
      const grew = ap.size_bytes > bp.size_bytes;
      const shrank = ap.size_bytes < bp.size_bytes;
      if (moved && bp.alignment !== 'aligned_1mib' && ap.alignment === 'aligned_1mib' && !grew && !shrank) {
        changeMap[ap.id] = 'Realinhada';
      } else if (moved && (grew || shrank)) {
        changeMap[ap.id] = 'Movida+Alter.';
      } else if (moved) {
        changeMap[ap.id] = 'Movida';
      } else if (grew) {
        changeMap[ap.id] = 'Expandida';
      } else if (shrank) {
        changeMap[ap.id] = 'Reduzida';
      }
    }

    renderDiskMap(el('map-before'), plan.before_disk, { compact: true });
    renderDiskMap(el('map-after'), plan.after_disk, { compact: true, changeMap });

    // Metrics strip
    el('metric-copy').textContent = formatBytes(plan.total_bytes_to_copy || 0);
    el('metric-ssd-write').textContent = formatBytes(plan.estimated_ssd_write_bytes || 0);
    const trimCount = Array.isArray(plan.trim_ranges_after_commit) ? plan.trim_ranges_after_commit.length : 0;
    if (plan.before_disk && plan.before_disk.is_ssd && plan.before_disk.trim_supported) {
      el('metric-trim').textContent = trimCount > 0 ? `Ativo — ${trimCount} faixa(s)` : 'Ativo (sem lacunas novas)';
    } else {
      el('metric-trim').textContent = 'Não aplicável';
    }
    el('metric-duration').textContent = formatDuration(plan.estimated_duration_sec || 0);

    const alignCheck = (plan.safety_checks || []).find((c) => c.code === 'SSD_ALIGNMENT');
    el('metric-align').textContent = alignCheck && alignCheck.passed ? '1 MiB garantido' : 'Requer atenção';

    // Operations table
    const tbody = el('operations-tbody');
    clearNode(tbody);
    const ops = Array.isArray(plan.operations) ? plan.operations : [];
    if (ops.length === 0) {
      const tr = document.createElement('tr');
      const td = makeEl('td', 'empty-cell', 'Nenhuma operação necessária: o disco já está na configuração desejada.');
      td.colSpan = 6;
      tr.appendChild(td);
      tbody.appendChild(tr);
    } else {
      for (const op of ops) {
        const tr = document.createElement('tr');
        tr.appendChild(makeEl('td', 'mono', op.step_number));

        const typeTd = document.createElement('td');
        typeTd.appendChild(makeEl('span', `op-badge op-${op.type}`, OP_LABELS[op.type] || op.type));
        tr.appendChild(typeTd);

        tr.appendChild(makeEl('td', '', op.partition_label || op.partition_id));

        let dirText = '—';
        if (op.type === 'move') {
          dirText = op.copy_direction === 'backward'
            ? 'Trás — seguro p/ sobreposição'
            : 'Frente';
        }
        tr.appendChild(makeEl('td', '', dirText));

        const lbaTd = makeEl('td', 'mono', `${op.old_start_lba}–${op.old_end_lba} → ${op.new_start_lba}–${op.new_end_lba}`);
        tr.appendChild(lbaTd);
        tr.appendChild(makeEl('td', '', op.reason || ''));
        tbody.appendChild(tr);
      }
    }

    // Safety checks
    const checksUl = el('safety-checks');
    clearNode(checksUl);
    for (const c of plan.safety_checks || []) {
      const li = makeEl('li', `check-item ${c.passed ? 'passed' : 'failed'}`);
      li.appendChild(makeEl('span', 'check-icon', c.passed ? '✓' : '✕'));
      const txt = document.createElement('div');
      txt.appendChild(makeEl('strong', '', c.name));
      txt.appendChild(makeEl('span', 'check-detail', c.detail));
      li.appendChild(txt);
      checksUl.appendChild(li);
    }

    // Warnings & Bootloader Notes
    const notesUl = el('plan-notes');
    clearNode(notesUl);
    const warnings = Array.isArray(plan.warnings) ? plan.warnings : [];
    const bootNotes = Array.isArray(plan.bootloader_notes) ? plan.bootloader_notes : [];
    if (warnings.length === 0 && bootNotes.length === 0) {
      notesUl.appendChild(makeEl('li', 'note-item', 'Nenhum alerta adicional de boot ou sistema de arquivos.'));
    } else {
      for (const w of warnings) {
        notesUl.appendChild(makeEl('li', 'note-item warning', w));
      }
      for (const n of bootNotes) {
        notesUl.appendChild(makeEl('li', 'note-item', n));
      }
    }

    const canExport = Boolean(plan && plan.plan_hash);
    el('btn-export-plan').disabled = !canExport;

    const needsOffline = plan.execution_mode === 'offline_preos_required';
    const isPhysical = state.mode === 'physical';
    const preosBtn = el('btn-schedule-preos');
    const applyBtn = el('btn-apply');

    // Update readiness summary inside offline banner when visible
    if (needsOffline) {
      renderPreOSOfflineDetails();
    }

    const canRun = Boolean(plan.verified && ops.length > 0 && !state.busy);
    if (isPhysical) {
      preosBtn.classList.remove('hidden');
      preosBtn.disabled = !canRun;
      if (needsOffline) {
        applyBtn.disabled = true;
        applyBtn.className = 'btn btn-secondary';
        preosBtn.className = 'btn btn-primary';
      } else {
        applyBtn.disabled = !canRun;
        applyBtn.className = 'btn btn-primary';
        preosBtn.className = 'btn btn-secondary';
      }
    } else {
      preosBtn.classList.add('hidden');
      preosBtn.disabled = true;
      applyBtn.className = 'btn btn-primary';
      applyBtn.disabled = !canRun;
    }
  }

  function renderPreOSOfflineDetails() {
    const sumEl = el('preos-readiness-summary');
    const listEl = el('preos-blocking-list');
    if (!sumEl || !listEl) return;
    clearNode(listEl);
    const p = state.preosStatus;
    if (!p) {
      sumEl.textContent = 'Verificando requisitos do Modo Pré-OS...';
      listEl.classList.add('hidden');
      return;
    }
    if (!p.supported) {
      sumEl.textContent = 'Ambiente atual não é Windows: o agendamento WinRE/BCD está disponível apenas no Windows 10/11.';
      listEl.classList.add('hidden');
      return;
    }
    const freeMiB = Math.round((p.staging_free_bytes || 0) / ONE_MIB);
    const fw = (p.firmware_type || 'unknown').toUpperCase();
    const bl = p.bitlocker_active ? 'ATIVO (suspender antes)' : 'Inativo/OK';
    sumEl.textContent = `Firmware: ${fw} · WinRE: ${p.winre_path ? 'OK' : 'ausente'} · Espaço livre (${p.staging_drive || 'C:'}): ${freeMiB} MiB · BitLocker: ${bl}`;

    const issues = Array.isArray(p.blocking_issues) ? p.blocking_issues : [];
    if (issues.length > 0) {
      for (const msg of issues) {
        listEl.appendChild(makeEl('li', '', msg));
      }
      listEl.classList.remove('hidden');
    } else {
      listEl.classList.add('hidden');
    }
  }

  function renderPreOSBanners() {
    const p = state.preosStatus;
    const pendingBanner = el('preos-pending-banner');
    const resultBanner = el('preos-result-banner');

    if (p && p.pending) {
      el('preos-pending-text').textContent =
        `${p.pending.goal_summary || p.pending.plan_id} (SHA-256: ${(p.pending.plan_hash || '').slice(0, 12)}…). O Windows entrará uma única vez no Modo Pré-OS e voltará automaticamente ao terminar. Use "Reiniciar agora" ou Iniciar → Reiniciar (não "Desligar"), mantenha o notebook na tomada e não desligue o computador durante a operação.`;
      pendingBanner.classList.remove('hidden');
    } else {
      pendingBanner.classList.add('hidden');
    }

    if (p && p.last_result) {
      const r = p.last_result;
      resultBanner.className = `alert preos-banner ${r.success ? 'alert-success' : 'alert-danger'}`;
      el('preos-result-title').textContent = r.success
        ? 'Último Modo Pré-OS concluído com sucesso'
        : 'Último Modo Pré-OS terminou com erro';
      el('preos-result-text').textContent = r.success
        ? `${r.goal_summary || r.plan_id} — ${r.steps_completed} etapas concluídas, ${formatBytes(r.bytes_copied || 0)} movidos.`
        : (r.error || 'Verifique o log abaixo para detalhes.');
      const logWrap = el('preos-result-log-wrap');
      const logPre = el('preos-result-log');
      if (Array.isArray(r.log_lines) && r.log_lines.length > 0) {
        logPre.textContent = r.log_lines.join('\n');
        logWrap.classList.remove('hidden');
      } else {
        logWrap.classList.add('hidden');
      }
      resultBanner.classList.remove('hidden');
    } else {
      resultBanner.classList.add('hidden');
    }
  }

  function renderPartitionTable() {
    const disk = activeDisk();
    const tbody = el('partition-tbody');
    clearNode(tbody);
    if (!disk) return;

    const parts = (disk.partitions || []).slice().sort((a, b) => a.start_lba - b.start_lba);
    if (!parts.length) {
      const tr = document.createElement('tr');
      const td = makeEl('td', 'empty-cell', 'Nenhuma partição encontrada neste disco.');
      td.colSpan = 9;
      tr.appendChild(td);
      tbody.appendChild(tr);
      return;
    }

    for (const p of parts) {
      const tr = document.createElement('tr');
      tr.appendChild(makeEl('td', 'mono', p.index));
      tr.appendChild(makeEl('td', '', partDisplayName(p)));
      tr.appendChild(makeEl('td', '', ROLE_LABELS[p.os_role] || p.os_role));
      tr.appendChild(makeEl('td', 'mono', FS_LABELS[p.filesystem] || p.filesystem));
      tr.appendChild(makeEl('td', 'mono', `${p.start_lba} – ${p.end_lba}`));
      tr.appendChild(makeEl('td', 'mono', formatBytes(p.size_bytes)));
      tr.appendChild(makeEl('td', 'mono', p.used_known ? formatBytes(p.used_bytes) : '—'));

      const alignTd = document.createElement('td');
      let alignCls = 'align-ok';
      let alignTxt = '1 MiB';
      if (p.alignment === 'aligned_4k') {
        alignCls = 'align-4k';
        alignTxt = '4 KiB';
      } else if (p.alignment !== 'aligned_1mib') {
        alignCls = 'align-bad';
        alignTxt = 'Desalinhada';
      }
      alignTd.appendChild(makeEl('span', `align-badge ${alignCls}`, alignTxt));
      tr.appendChild(alignTd);

      const guidInfo = p.unique_guid || p.type_guid || (p.mbr_type ? `MBR 0x${p.mbr_type.toString(16).toUpperCase().padStart(2, '0')}` : '—');
      const gTd = makeEl('td', 'guid-cell mono', guidInfo);
      gTd.title = `${p.type_guid ? `Tipo: ${p.type_guid}\n` : ''}${p.unique_guid ? `PARTUUID: ${p.unique_guid}` : ''}`;
      tr.appendChild(gTd);
      tbody.appendChild(tr);
    }
  }

  function renderPlanIdle(message) {
    el('plan-error').classList.add('hidden');
    el('reorg-banner').classList.add('hidden');
    el('offline-banner').classList.add('hidden');
    el('plan-goal').textContent = message || 'Ajuste os controles acima para planejar uma nova operação.';

    const vBadge = el('plan-verified-badge');
    vBadge.className = 'status-pill status-ok';
    vBadge.textContent = 'Concluído';
    el('plan-hash-badge').classList.add('hidden');

    el('btn-export-plan').disabled = true;
    el('btn-apply').disabled = true;
    el('btn-schedule-preos').disabled = true;
    el('btn-schedule-preos').classList.add('hidden');

    const disk = activeDisk();
    if (disk) {
      renderDiskMap(el('map-before'), disk, { compact: true });
      renderDiskMap(el('map-after'), disk, { compact: true });
    }
    el('metric-copy').textContent = '—';
    el('metric-ssd-write').textContent = '—';
    el('metric-trim').textContent = '—';
    el('metric-duration').textContent = '—';
    el('metric-align').textContent = '—';

    const tbody = el('operations-tbody');
    clearNode(tbody);
    const tr = document.createElement('tr');
    const td = makeEl('td', 'empty-cell', 'Ajuste os controles acima para planejar uma nova operação.');
    td.colSpan = 6;
    tr.appendChild(td);
    tbody.appendChild(tr);

    clearNode(el('safety-checks'));
    clearNode(el('plan-notes'));
  }

  function renderAll(applySmartDefaults = false, autoPlan = true) {
    updateHeader();
    renderPreOSBanners();
    renderDiskSelector();
    const hasDisk = Boolean(activeDisk());
    for (const id of ['current-map-section', 'workbench', 'plan-panel', 'audit-section']) {
      const node = el(id);
      if (node) node.classList.toggle('hidden', !hasDisk);
    }
    if (window.PM.onRender) window.PM.onRender();
    if (!hasDisk) return;
    renderCurrentMap();
    populateWorkbenchSelectors(applySmartDefaults);
    renderPartitionTable();
    if (autoPlan) {
      schedulePlan(true);
    }
    if (state.auditVisible) {
      void loadAudit(false);
    }
  }

  async function loadInitialState() {
    if (!state.token) {
      showAuthError('Feche esta janela e abra o Partition Manual de novo.');
      return;
    }
    try {
      await refreshStatusAndDisks();
      renderAll(true);
    } catch (err) {
      showToast(err.message || 'Falha ao carregar estado inicial.', 'error');
    }
  }

  async function refreshStatusAndDisks() {
    // The Pre-OS check runs slow Windows tools, so it must not hold back the disk list.
    apiFetch('/api/preos/status').then((resp) => {
      state.preosStatus = resp;
      renderPreOSBanners();
      if (state.currentPlan && !state.busy) renderPlan(state.currentPlan);
    }).catch(() => { /* optional */ });
    const [status, disksResp] = await Promise.all([
      apiFetch('/api/status'),
      apiFetch('/api/disks'),
    ]);
    state.status = status;
    state.mode = disksResp.mode || status.mode;
    state.disks = Array.isArray(disksResp.disks) ? disksResp.disks : [];
    if (!state.disks.some((d) => d.id === state.activeDiskId)) {
      state.activeDiskId = disksResp.active_disk_id || (state.disks[0] && state.disks[0].id) || '';
    }
  }

  async function reloadPhysicalDisks() {
    if (state.busy) return;
    const btn = el('btn-refresh-disks');
    btn.disabled = true;
    try {
      await apiFetch('/api/physical/reload', { method: 'POST' });
      await refreshStatusAndDisks();
      state.selectedPartitionId = '';
      state.currentPlan = null;
      renderAll(true);
      showToast('Discos lidos novamente.', 'ok');
    } catch (err) {
      showToast(err.message || 'Falha ao ler os discos.', 'error');
    } finally {
      btn.disabled = false;
    }
  }

  async function loadAudit(forceCopy) {
    const disk = activeDisk();
    const qs = disk ? `?disk_id=${encodeURIComponent(disk.id)}` : '';
    try {
      const report = await apiFetch(`/api/audit${qs}`);
      state.auditCache = report;
      const jsonText = JSON.stringify(report, null, 2);
      el('audit-json-pre').textContent = jsonText;
      if (forceCopy) {
        await copyText(jsonText);
        showToast('Relatório JSON copiado para a área de transferência.', 'ok');
      }
    } catch (err) {
      showToast(err.message || 'Falha ao obter auditoria JSON.', 'error');
    }
  }

  async function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      return;
    }
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    document.execCommand('copy');
    document.body.removeChild(ta);
  }

  function exportPlanJSON() {
    if (!state.currentPlan) return;
    const blob = new Blob([JSON.stringify(state.currentPlan, null, 2)], { type: 'application/json' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `${state.currentPlan.plan_id || 'partition-manual-plan'}.json`;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    showToast('Plano JSON exportado.', 'ok');
  }

  function openConfirmModal(action = 'apply') {
    const plan = state.currentPlan;
    if (!plan || !plan.verified) return;
    state.modalAction = action;

    const isPreOS = action === 'preos';
    el('confirm-modal-title').textContent = isPreOS
      ? 'Agendar no Modo Pré-OS (ao reiniciar)'
      : 'Confirmar Aplicação do Plano';
    el('btn-modal-confirm').textContent = isPreOS
      ? 'Confirmar e Agendar Pré-OS'
      : 'Confirmar e Executar';

    el('confirm-summary').textContent =
      `${plan.goal_summary} (${plan.operations.length} etapas, ${formatBytes(plan.total_bytes_to_copy || 0)} a copiar).`;

    const warn = el('confirm-mode-warning');
    if (isPreOS) {
      warn.textContent = 'O programa copiará o Winre.wim para uma imagem temporária em RAM, incluirá o executável + plano verificado (SHA-256) e agendará UMA única inicialização (bcdedit /bootsequence). Nenhuma partição será alterada agora — só após você reiniciar. '
        + 'ANTES DE CONFIRMAR: (1) faça backup dos seus arquivos importantes — se faltar energia enquanto o Windows estiver sendo movido, ele pode não ligar mais; '
        + '(2) deixe o notebook ligado na tomada; '
        + '(3) depois de agendar, use o botão "Reiniciar agora" ou Iniciar → Reiniciar — NÃO use "Desligar" (com a Inicialização Rápida do Windows o disco pode ser alterado com o Windows meio hibernado e corromper arquivos); '
        + '(4) não desligue nem force o desligamento do computador enquanto a operação roda no Modo Pré-OS — ele reinicia sozinho no Windows ao terminar.';
    } else if (state.mode === 'image') {
      warn.textContent = 'As operações serão gravadas no arquivo de imagem aberto, com journal transacional e releitura da tabela de partições.';
    } else {
      warn.textContent = 'ATENÇÃO: as alterações serão gravadas no disco de verdade. Faça backup dos seus arquivos importantes antes de continuar e não desligue o computador durante a operação.';
    }

    const offlineWrap = el('confirm-offline-wrap');
    const offlineCheck = el('confirm-offline-check');
    offlineCheck.checked = false;
    if (!isPreOS && plan.execution_mode === 'offline_preos_required') {
      offlineWrap.classList.remove('hidden');
    } else {
      offlineWrap.classList.add('hidden');
    }

    const physWrap = el('confirm-physical-wrap');
    const physInput = el('confirm-input');
    physInput.value = '';
    if (state.mode === 'physical' || isPreOS) {
      physWrap.classList.remove('hidden');
    } else {
      physWrap.classList.add('hidden');
    }

    el('confirm-modal').classList.remove('hidden');
    if (state.mode === 'physical' || isPreOS) {
      physInput.focus();
    }
  }

  function closeConfirmModal() {
    el('confirm-modal').classList.add('hidden');
  }

  async function submitApply() {
    const plan = state.currentPlan;
    if (!plan) return;
    const isPreOS = state.modalAction === 'preos';

    const needsOffline = !isPreOS && plan.execution_mode === 'offline_preos_required';
    const allowOffline = el('confirm-offline-check').checked;
    if (needsOffline && !allowOffline) {
      showToast('Confirme a ciência de execução offline Pré-OS para continuar.', 'error');
      return;
    }

    const confirmText = el('confirm-input').value.trim();
    if ((state.mode === 'physical' || isPreOS) && !['CONFIRMAR', 'CONFIRM'].includes(confirmText.toUpperCase())) {
      showToast(`Digite exatamente CONFIRMAR para ${isPreOS ? 'agendar no Modo Pré-OS' : 'aplicar no disco físico'}.`, 'error');
      return;
    }

    closeConfirmModal();
    state.busy = true;
    el('btn-apply').disabled = true;
    el('btn-schedule-preos').disabled = true;

    const progPanel = el('progress-panel');
    progPanel.className = 'progress-panel';
    el('progress-title').textContent = isPreOS ? 'Preparando Modo Pré-OS...' : 'Aplicando alterações...';
    el('progress-percent').textContent = '0%';
    el('progress-bar').style.width = '0%';
    el('progress-message').textContent = isPreOS ? 'Validando requisitos e disco...' : 'Enviando plano verificado...';
    el('progress-stats').textContent = '';

    try {
      const endpoint = isPreOS ? '/api/preos/schedule' : '/api/apply';
      const payload = isPreOS
        ? { plan_id: plan.plan_id, plan_hash: plan.plan_hash, confirm_text: confirmText }
        : { plan_id: plan.plan_id, plan_hash: plan.plan_hash, confirm_text: confirmText, allow_offline: allowOffline };
      const resp = await apiFetch(endpoint, {
        method: 'POST',
        body: JSON.stringify(payload),
      });
      streamJobEvents(resp.job_id);
    } catch (err) {
      state.busy = false;
      progPanel.className = 'progress-panel error';
      el('progress-title').textContent = 'Nada foi alterado';
      el('progress-message').textContent = err.message || 'Erro desconhecido';
      showToast(err.message || 'Falha ao executar solicitação.', 'error');
      if (err.status === 409) {
        try {
          await refreshStatusAndDisks();
        } catch (_) { /* keep the old view */ }
        state.currentPlan = null;
        renderAll(false);
      } else {
        if (state.currentPlan) renderPlan(state.currentPlan);
      }
    }
  }

  async function submitRecover() {
    const rec = ((state.status && state.status.recoveries) || [])[0];
    if (!rec || state.busy) return;
    state.busy = true;
    state.modalAction = 'recover';
    el('btn-apply').disabled = true;
    el('btn-schedule-preos').disabled = true;
    el('recovery-banner').classList.add('hidden');
    el('progress-panel').className = 'progress-panel';
    el('progress-title').textContent = 'Continuando a movimentação...';
    el('progress-message').textContent = 'Não desligue o computador.';
    el('progress-stats').textContent = '';
    try {
      const resp = await apiFetch('/api/recover', {
        method: 'POST',
        body: JSON.stringify({ plan_id: rec.plan_id }),
      });
      streamJobEvents(resp.job_id);
    } catch (err) {
      state.busy = false;
      el('progress-panel').className = 'progress-panel error';
      el('progress-title').textContent = 'Não foi possível continuar';
      el('progress-message').textContent = err.message || 'Erro desconhecido';
      updateHeader();
    }
  }

  function streamJobEvents(jobId) {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
    const url = `/api/jobs/${encodeURIComponent(jobId)}/events?token=${encodeURIComponent(state.token)}`;
    const es = new EventSource(url);
    state.eventSource = es;

    es.onmessage = async (ev) => {
      let data;
      try {
        data = JSON.parse(ev.data);
      } catch (_) {
        return;
      }

      const pct = Math.max(0, Math.min(100, Number(data.percent) || 0));
      el('progress-percent').textContent = `${pct.toFixed(0)}%`;
      el('progress-bar').style.width = `${pct}%`;
      el('progress-message').textContent = data.message || 'Processando...';
      if (data.total_bytes > 0) {
        const speed = data.speed_mbps > 0 ? ` · ${data.speed_mbps.toFixed(0)} MB/s` : '';
        el('progress-stats').textContent = `${formatBytes(data.bytes_copied || 0)} / ${formatBytes(data.total_bytes)}${speed}`;
      } else if (data.total_steps > 0) {
        el('progress-stats').textContent = `Etapa ${data.step_number || 0}/${data.total_steps}`;
      }

      if (data.done) {
        es.close();
        state.eventSource = null;
        state.busy = false;
        const panel = el('progress-panel');
        if (data.error) {
          panel.className = 'progress-panel error';
          el('progress-title').textContent = 'Execução interrompida com erro';
          el('progress-message').textContent = data.error;
          showToast(data.error, 'error');
        } else {
          panel.className = 'progress-panel done';
          el('progress-title').textContent = 'Operação concluída';
          showToast(data.message || 'Operação concluída com sucesso.', 'ok');
        }
        try {
          await refreshStatusAndDisks();
          state.currentPlan = null;
          renderAll(true, false);
          const halfMoved = ((state.status && state.status.recoveries) || []).length > 0;
          renderPlanIdle(data.error
            ? halfMoved
              ? 'A movimentação parou pela metade. Clique em "Continuar movimentação" no aviso acima antes de qualquer outra coisa.'
              : 'A execução parou com erro. O mapa acima mostra o disco como ele está agora; ajuste os controles para gerar um novo plano.'
            : (state.modalAction === 'preos'
              ? 'Modo Pré-OS agendado! Clique em "Reiniciar Agora" no aviso acima quando estiver pronto.'
              : 'Alterações aplicadas com sucesso. Ajuste os controles acima para planejar uma nova operação.'));
        } catch (refreshErr) {
          showToast(refreshErr.message || 'Falha ao atualizar layout do disco.', 'error');
        }
      }
    };

    es.onerror = () => {
      if (es.readyState === EventSource.CLOSED && state.busy) {
        state.busy = false;
        if (state.currentPlan) renderPlan(state.currentPlan);
        el('progress-panel').className = 'progress-panel error';
        el('progress-title').textContent = 'Conexão de progresso encerrada';
      }
    };
  }

  function wireEvents() {
    el('btn-elevate').addEventListener('click', async () => {
      const btn = el('btn-elevate');
      btn.disabled = true;
      try {
        const resp = await apiFetch('/api/elevate', { method: 'POST' });
        el('gate-title').textContent = 'Reaberto como administrador';
        el('gate-text').textContent = resp.message || 'O programa foi reaberto como administrador em uma nova janela. Esta janela pode ser fechada.';
        btn.classList.add('hidden');
      } catch (err) {
        btn.disabled = false;
        showToast(err.message || 'Não foi possível reabrir como administrador.', 'error');
      }
    });

    el('btn-recover').addEventListener('click', () => void submitRecover());

    el('btn-preos-reboot').addEventListener('click', async () => {
      const btn = el('btn-preos-reboot');
      btn.disabled = true;
      try {
        const resp = await apiFetch('/api/preos/reboot', { method: 'POST' });
        showToast(resp.message || 'Reiniciando para o Modo Pré-OS...', 'ok');
      } catch (err) {
        btn.disabled = false;
        showToast(err.message || 'Falha ao reiniciar.', 'error');
      }
    });

    el('btn-preos-cancel').addEventListener('click', async () => {
      try {
        state.preosStatus = await apiFetch('/api/preos/cancel', { method: 'POST' });
        renderPreOSBanners();
        if (state.currentPlan) renderPlan(state.currentPlan);
        showToast('Agendamento Pré-OS cancelado e arquivos temporários removidos.', 'ok');
      } catch (err) {
        showToast(err.message || 'Falha ao cancelar agendamento.', 'error');
      }
    });

    el('btn-preos-dismiss').addEventListener('click', async () => {
      try {
        state.preosStatus = await apiFetch('/api/preos/dismiss-result', { method: 'POST' });
        renderPreOSBanners();
      } catch (err) {
        showToast(err.message || 'Falha ao dispensar aviso.', 'error');
      }
    });

    el('btn-refresh-disks').addEventListener('click', () => void reloadPhysicalDisks());
    el('btn-replan').addEventListener('click', () => {
      state.currentPlan = null;
      void requestPlan();
    });

    el('tab-transfer').addEventListener('click', () => setActiveTab('transfer'));
    el('tab-resize').addEventListener('click', () => setActiveTab('resize'));
    el('tab-compact').addEventListener('click', () => setActiveTab('compact'));
    el('tab-move').addEventListener('click', () => setActiveTab('move'));

    el('transfer-source').addEventListener('change', () => {
      syncTransferBounds(false);
      schedulePlan();
    });
    el('transfer-target').addEventListener('change', () => {
      syncTransferBounds(false);
      schedulePlan();
    });
    el('transfer-slider').addEventListener('input', (ev) => {
      el('transfer-amount-gb').value = ev.target.value;
      schedulePlan();
    });
    el('transfer-amount-gb').addEventListener('input', (ev) => {
      const v = parseInt(ev.target.value, 10);
      if (Number.isFinite(v) && v >= 1) {
        const slider = el('transfer-slider');
        slider.value = String(Math.min(Number(slider.max), Math.max(Number(slider.min), v)));
        schedulePlan();
      }
    });
    el('transfer-use-free').addEventListener('change', () => {
      syncTransferBounds(false);
      schedulePlan();
    });
    el('transfer-allow-system').addEventListener('change', () => schedulePlan());

    el('resize-partition').addEventListener('change', () => {
      syncResizeControls(true);
      schedulePlan();
    });
    el('resize-slider').addEventListener('input', (ev) => {
      el('resize-size-input').value = ev.target.value;
      schedulePlan();
    });
    el('resize-size-input').addEventListener('input', (ev) => {
      const v = parseInt(ev.target.value, 10);
      if (Number.isFinite(v) && v >= 1) {
        const slider = el('resize-slider');
        slider.value = String(Math.min(Number(slider.max), Math.max(Number(slider.min), v)));
        schedulePlan();
      }
    });
    el('resize-allow-system').addEventListener('change', () => schedulePlan());

    el('move-partition').addEventListener('change', () => {
      syncMoveControls(true);
      schedulePlan();
    });
    el('move-slider').addEventListener('input', (ev) => {
      el('move-start-input').value = ev.target.value;
      schedulePlan();
    });
    el('move-start-input').addEventListener('input', (ev) => {
      const v = parseInt(ev.target.value, 10);
      if (Number.isFinite(v) && v >= 1) {
        const slider = el('move-slider');
        slider.value = String(Math.min(Number(slider.max), Math.max(Number(slider.min), v)));
        schedulePlan();
      }
    });
    el('move-auto-shift').addEventListener('change', () => schedulePlan());

    el('compact-after').addEventListener('change', () => schedulePlan());
    el('compact-realign').addEventListener('change', () => schedulePlan());
    el('compact-allow-system').addEventListener('change', () => schedulePlan());
    el('btn-plan-compact').addEventListener('click', () => {
      void requestPlan();
    });

    el('btn-export-plan').addEventListener('click', exportPlanJSON);
    el('btn-schedule-preos').addEventListener('click', () => openConfirmModal('preos'));
    el('btn-apply').addEventListener('click', () => openConfirmModal('apply'));
    el('btn-modal-cancel').addEventListener('click', closeConfirmModal);
    el('btn-modal-confirm').addEventListener('click', () => void submitApply());
    el('confirm-modal').addEventListener('click', (ev) => {
      if (ev.target === el('confirm-modal')) closeConfirmModal();
    });

    el('btn-toggle-audit').addEventListener('click', () => {
      state.auditVisible = !state.auditVisible;
      const panel = el('audit-json-panel');
      const btn = el('btn-toggle-audit');
      panel.classList.toggle('hidden', !state.auditVisible);
      btn.setAttribute('aria-expanded', state.auditVisible ? 'true' : 'false');
      btn.textContent = state.auditVisible ? 'Ocultar JSON de Auditoria' : 'Ver JSON de Auditoria';
      if (state.auditVisible) {
        void loadAudit(false);
      }
    });

    el('btn-copy-audit').addEventListener('click', () => {
      void loadAudit(true);
    });
  }

  // Used by tools.js.
  window.PM = {
    state, el, makeEl, clearNode, formatBytes, formatDuration, partDisplayName, topLevelPartitions, unitBytes, unitName,
    mediaBadgeInfo, computeDiskHealth, isUserPartition, colorForRole, attachTooltip, makeClickable, renderDiskMap,
    renderLegend, showToast, apiFetch, refreshStatusAndDisks, renderAll, renderPlan, renderPlanIdle, schedulePlan,
    setActiveTab, onPartitionClicked, ROLE_LABELS, FS_LABELS, onRender: null, activeDisk,
  };

  document.addEventListener('DOMContentLoaded', () => {
    wireEvents();
    window.PM.start = loadInitialState();
  });
})();
