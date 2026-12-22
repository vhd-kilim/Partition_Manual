// The tools beside the resize planner: disks, more space, clone, usage, recovery and settings.
(() => {
  'use strict';

  const PM = window.PM;
  const { state, el, makeEl, clearNode, formatBytes, apiFetch, showToast, partDisplayName, topLevelPartitions } = PM;
  const ONE_MIB = 1024 * 1024;
  const ONE_GIB = 1024 * ONE_MIB;
  const TITLES = {
    disks: 'Discos',
    clone: 'Clonar',
    usage: 'O que ocupa o disco',
    recover: 'Recuperar partição',
    resize: 'Redimensionar e mover',
    technical: 'Dados técnicos',
    settings: 'Configurações',
  };

  const post = (path, body) => apiFetch(path, { method: 'POST', body: JSON.stringify(body) });
  const diskName = (d) => `${d.model || `Disco ${d.disk_number}`} (${formatBytes(d.size_bytes)})`;
  const usable = (d) => (d.gaps || []).filter((g) => g.size_bytes >= 8 * ONE_MIB);

  function button(text, cls, action) {
    const b = makeEl('button', `btn ${cls}`, text);
    b.type = 'button';
    b.addEventListener('click', action);
    return b;
  }

  function fillSelect(select, options, keep = true) {
    const old = select.value;
    clearNode(select);
    for (const [value, text] of options) select.appendChild(new Option(text, value));
    if (keep && options.some(([v]) => v === old)) select.value = old;
  }

  // --- Navigation ---

  function showView(view) {
    if (state.busy) return;
    if (state.view !== view) {
      state.currentPlan = null;
      state.view = view;
      PM.renderPlanIdle();
      el('plan-verified-badge').className = 'status-pill status-neutral';
      el('plan-verified-badge').textContent = 'Aguardando plano';
      el('progress-panel').classList.add('hidden');
    }
    for (const n of document.querySelectorAll('.nav-item[data-view]')) n.classList.toggle('active', n.dataset.view === view);
    layoutViews();
    document.querySelector('.content').scrollTop = 0;
    if (view === 'resize') PM.schedulePlan(true);
    if (view === 'clone') void previewClone();
    if (view === 'space') void loadGrow();
    if (view === 'recover') void loadLost();
  }

  function layoutViews() {
    for (const n of document.querySelectorAll('.view')) n.classList.toggle('hidden', !n.dataset.view.split(' ').includes(state.view));
    el('view-title').textContent = TITLES[state.view] || spaceLabel();
    if (state.view === 'space') el('plan-panel').parentElement.classList.toggle('hidden', !state.currentPlan && el('progress-panel').classList.contains('hidden'));
    el('btn-replan').classList.toggle('hidden', state.view === 'space');
  }

  function windowsPartition() {
    for (const d of state.disks) {
      const p = d.partitions.find((x) => x.is_active_os);
      if (p) return { disk: d, part: p };
    }
    return null;
  }

  function spaceLabel() {
    const w = windowsPartition();
    return w ? `Mais espaço no ${w.part.drive_letter || 'Windows'}` : 'Mais espaço';
  }

  // --- Jobs ---

  let jobId = '';

  // runJob starts a job, shows its progress until the end and tells whether it worked.
  async function runJob(title, path, body, options = {}) {
    if (state.busy) return false;
    let started;
    try {
      started = await post(path, body);
    } catch (err) {
      showResult(title, err.message, true);
      return false;
    }
    state.busy = true;
    jobId = started.job_id;
    el('job-title').textContent = title;
    el('job-message').textContent = '...';
    el('job-message').className = 'modal-summary';
    el('job-percent').textContent = '';
    el('job-stats').textContent = '';
    el('job-bar').style.width = '0%';
    el('job-track').className = 'progress-track waiting';
    el('job-track').parentElement.querySelector('.progress-meta').classList.remove('hidden');
    el('job-cancel').classList.toggle('hidden', !options.cancelable);
    el('job-cancel').disabled = false;
    el('job-close').classList.add('hidden');
    el('job-modal').classList.remove('hidden');

    const last = await follow(jobId, options.onProgress);
    state.busy = false;
    jobId = '';
    try {
      await PM.refreshStatusAndDisks();
      PM.renderAll(false, false);
    } catch (_) { /* the result matters more */ }
    if (last.phase === 'canceled') {
      el('job-modal').classList.add('hidden');
      showToast('Cancelado.');
    } else if (last.error) {
      showResult(title, last.error, true);
    } else if (options.quiet) {
      el('job-modal').classList.add('hidden');
    } else {
      showResult('Pronto', last.message, false);
    }
    return !last.error;
  }

  function follow(id, onProgress) {
    return new Promise((resolve) => {
      const es = new EventSource(`/api/jobs/${encodeURIComponent(id)}/events?token=${encodeURIComponent(state.token)}`);
      es.onmessage = (ev) => {
        let data;
        try {
          data = JSON.parse(ev.data);
        } catch (_) {
          return;
        }
        if (data.done) {
          es.close();
          resolve(data);
          return;
        }
        el('job-message').textContent = data.message || '';
        const known = data.total_bytes > 0;
        el('job-track').classList.toggle('waiting', !known);
        el('job-bar').style.width = `${known ? Math.min(100, data.percent) : 0}%`;
        el('job-percent').textContent = known ? `${Math.floor(Math.min(100, data.percent))}%` : '';
        let stats = '';
        if (data.total_bytes > 100) {
          stats = `${formatBytes(data.bytes_copied || 0)} / ${formatBytes(data.total_bytes)}`;
          if (data.speed_mbps > 1) {
            const left = (data.total_bytes - (data.bytes_copied || 0)) / 1e6 / data.speed_mbps;
            stats += ` · ${data.speed_mbps.toFixed(0)} MB/s · ${PM.formatDuration(Math.ceil(left))}`;
          }
        }
        el('job-stats').textContent = stats;
        if (onProgress) onProgress();
      };
      es.onerror = () => {
        if (es.readyState === EventSource.CLOSED) resolve({ error: 'O programa parou de responder. Abra-o de novo e confira os discos.' });
      };
    });
  }

  function showResult(title, message, isError) {
    el('job-title').textContent = isError ? 'Não deu certo' : title;
    el('job-message').textContent = message;
    el('job-message').className = `modal-summary alert ${isError ? 'alert-danger' : 'alert-success'}`;
    el('job-track').className = 'hidden';
    el('job-track').parentElement.querySelector('.progress-meta').classList.add('hidden');
    el('job-cancel').classList.add('hidden');
    el('job-close').classList.remove('hidden');
    el('job-modal').classList.remove('hidden');
    el('job-close').focus();
  }

  // --- Dialogs ---

  // ask shows a small form. Fields: {id, label, type, value, options, hint, show(values)}.
  // It resolves with the values, or null if the person gave up.
  function ask({ title, text, fields = [], ok, danger, confirm, check }) {
    return new Promise((resolve) => {
      const body = el('form-body');
      clearNode(body);
      el('form-title').textContent = title;
      if (text) body.appendChild(makeEl('div', danger ? 'alert alert-warning' : 'modal-summary', text));
      const inputs = {};
      const rows = [];
      for (const f of fields) {
        let input;
        const row = makeEl('div', f.type === 'checkbox' ? '' : 'field-group');
        if (f.type === 'checkbox') {
          const label = makeEl('label', 'checkbox-label');
          input = makeEl('input');
          input.type = 'checkbox';
          input.checked = Boolean(f.value);
          label.appendChild(input);
          label.appendChild(makeEl('span', '', f.label));
          row.appendChild(label);
        } else {
          const label = makeEl('label', 'field-label', f.label);
          label.htmlFor = `form-${f.id}`;
          row.appendChild(label);
          if (f.options) {
            input = makeEl('select', 'select-control full');
            for (const [value, name] of f.options) input.appendChild(new Option(name, value));
          } else {
            input = makeEl('input', 'text-control');
            input.type = f.type || 'text';
            if (f.max) input.max = String(f.max);
            if (f.type === 'number') input.min = '1';
            if (f.maxLength) input.maxLength = f.maxLength;
          }
          input.id = `form-${f.id}`;
          if (f.value !== undefined) input.value = String(f.value);
          row.appendChild(input);
        }
        if (f.hint) row.appendChild(makeEl('span', 'field-hint', f.hint));
        inputs[f.id] = input;
        rows.push([row, f]);
        body.appendChild(row);
      }
      if (confirm) {
        const row = makeEl('div', 'field-group');
        const label = makeEl('label', 'field-label', 'Para continuar, digite CONFIRMAR:');
        label.htmlFor = 'form-confirm';
        row.appendChild(label);
        inputs.confirm_text = makeEl('input', 'text-control mono');
        inputs.confirm_text.id = 'form-confirm';
        row.appendChild(inputs.confirm_text);
        body.appendChild(row);
      }
      const problem = makeEl('div', 'alert alert-danger hidden');
      body.appendChild(problem);
      const okBtn = el('form-ok');
      okBtn.textContent = ok;
      okBtn.className = `btn ${danger ? 'btn-danger' : 'btn-primary'}`;

      const values = () => Object.fromEntries(Object.entries(inputs).map(([k, i]) => [k, i.type === 'checkbox' ? i.checked : i.value.trim()]));
      const update = () => {
        const v = values();
        for (const [row, f] of rows) if (f.show) row.classList.toggle('hidden', !f.show(v));
        okBtn.disabled = Boolean(confirm) && !['CONFIRMAR', 'CONFIRM'].includes(v.confirm_text.toUpperCase());
      };
      body.oninput = update;
      update();

      const finish = (result) => {
        el('form-modal').classList.add('hidden');
        document.removeEventListener('keydown', onKey);
        resolve(result);
      };
      const onKey = (ev) => {
        if (ev.key === 'Escape') finish(null);
      };
      document.addEventListener('keydown', onKey);
      el('form-cancel').onclick = () => finish(null);
      el('form-card').onsubmit = (ev) => {
        ev.preventDefault();
        const v = values();
        const wrong = check && check(v);
        if (wrong) {
          problem.textContent = wrong;
          problem.classList.remove('hidden');
          return;
        }
        finish(v);
      };
      el('form-modal').classList.remove('hidden');
      const first = Object.values(inputs)[0];
      (first || okBtn).focus();
      if (first && first.select) first.select();
    });
  }

  const FORMATS = [['ntfs', 'NTFS (recomendado para Windows)'], ['exfat', 'exFAT (pendrives e cartões grandes)'], ['fat32', 'FAT32 (até 32 GB, máxima compatibilidade)']];

  async function letterOptions() {
    try {
      const r = await apiFetch('/api/letters');
      return (r.free || []).map((l) => [l, l]);
    } catch (_) {
      return [];
    }
  }

  // --- Disks view ---

  function selection() {
    const disk = PM.activeDisk();
    if (!disk) return {};
    return {
      disk,
      part: disk.partitions.find((p) => p.id === state.selectedPartitionId) || null,
      gap: disk.gaps && disk.gaps.find((g) => g.start_lba === state.selectedGap) || null,
    };
  }

  function select(diskId, partId, gapStart) {
    if (state.activeDiskId !== diskId) state.currentPlan = null;
    state.activeDiskId = diskId;
    state.selectedPartitionId = partId || '';
    state.selectedGap = gapStart === undefined ? null : gapStart;
    PM.renderAll(false, false);
  }

  function renderDisks() {
    const rows = el('disk-rows');
    clearNode(rows);
    for (const d of state.disks) {
      const row = makeEl('div', `disk-row${d.id === state.activeDiskId ? ' selected' : ''}`);
      const info = makeEl('button', 'disk-info');
      info.type = 'button';
      info.appendChild(makeEl('strong', '', `Disco ${d.disk_number}`));
      info.appendChild(makeEl('span', 'disk-info-model', d.model || ''));
      const table = d.table_type === 'gpt' || d.table_type === 'mbr' ? d.table_type.toUpperCase() : 'Não inicializado';
      info.appendChild(makeEl('span', 'disk-info-meta', `${formatBytes(d.size_bytes)} · ${PM.mediaBadgeInfo(d).text} · ${table}`));
      info.addEventListener('click', () => select(d.id));
      row.appendChild(info);
      const map = makeEl('div', 'disk-map');
      PM.renderDiskMap(map, d, {
        interactive: true,
        onPartition: (p) => select(d.id, p.id),
        onGap: (g) => select(d.id, '', g.start_lba),
      });
      row.appendChild(map);
      rows.appendChild(row);
    }
    if (!state.disks.length) rows.appendChild(makeEl('div', 'card empty-state', 'Nenhum disco encontrado.'));
    renderActions();
    renderSelection();
  }

  function renderActions() {
    const bar = el('disk-actions');
    clearNode(bar);
    const { disk, part, gap } = selection();
    if (!disk) return;
    const add = (text, enabled, action, cls = 'btn-outline') => {
      const b = button(text, `${cls} btn-sm`, action);
      b.disabled = !enabled || state.busy;
      bar.appendChild(b);
    };
    const physical = state.mode === 'physical';
    const vital = part && (part.is_active_os || (part.is_system_critical && disk.partitions.some((p) => p.is_active_os) && part.os_role === 'efi'));
    const unknownTable = disk.table_type !== 'gpt' && disk.table_type !== 'mbr';
    const windowsVolume = part && ['ntfs', 'fat32', 'exfat', 'refs'].includes(part.filesystem);
    if (unknownTable && !disk.partitions.length) add('Inicializar disco...', true, () => initDisk(disk), 'btn-primary');
    add('Criar partição...', gap && !unknownTable && gap.size_bytes >= 8 * ONE_MIB, () => createPartition(disk, gap), gap ? 'btn-primary' : 'btn-outline');
    add('Formatar...', physical && part && !vital && !part.is_extended, () => formatPartition(disk, part));
    add('Apagar...', part && !vital, () => deletePartition(disk, part));
    add('Redimensionar...', part && !part.is_logical, () => openPlanner('resize', part));
    add('Mover...', part && !part.is_logical, () => openPlanner('move', part));
    add('Trocar letra...', physical && windowsVolume && !part.is_active_os, () => changeLetter(disk, part));
    add('Trocar nome...', physical && windowsVolume, () => changeLabel(disk, part));
    add('Clonar...', part || disk.partitions.length, () => openClone(disk, part));
    add('Ver o que ocupa', part && part.drive_letter, () => openUsage(part));
    if (disk.table_type === 'mbr') add('Converter para GPT...', true, () => convertDisk(disk));
  }

  function renderSelection() {
    const box = el('selection-info');
    clearNode(box);
    const { disk, part, gap } = selection();
    box.classList.toggle('hidden', !disk);
    if (!disk) return;
    const facts = [];
    let title;
    if (part) {
      title = partDisplayName(part);
      facts.push(['Tamanho', formatBytes(part.size_bytes)]);
      if (part.used_known) facts.push(['Usado', formatBytes(part.used_bytes)], ['Livre', formatBytes(part.free_bytes)]);
      facts.push(['Formato', PM.FS_LABELS[part.filesystem] || part.filesystem], ['Função', PM.ROLE_LABELS[part.os_role] || part.os_role]);
      if (part.is_active_os) facts.push(['Situação', 'É o Windows que está em uso']);
    } else if (gap) {
      title = 'Espaço não alocado';
      facts.push(['Tamanho', formatBytes(gap.size_bytes)]);
    } else {
      title = diskName(disk);
      facts.push(['Partições', String(disk.partitions.length)], ['Situação', PM.computeDiskHealth(disk).text]);
      if (disk.serial) facts.push(['Número de série', disk.serial]);
      facts.push(['Dica', 'Clique em uma partição ou em um espaço livre para ver o que dá para fazer.']);
    }
    box.appendChild(makeEl('h2', 'card-title', title));
    const list = makeEl('dl', 'facts');
    for (const [k, v] of facts) {
      const item = makeEl('div');
      item.appendChild(makeEl('dt', '', k));
      item.appendChild(makeEl('dd', '', v));
      list.appendChild(item);
    }
    box.appendChild(list);
  }

  async function initDisk(disk) {
    const v = await ask({
      title: 'Inicializar disco',
      danger: true,
      text: `O disco ${diskName(disk)} não tem tabela de partições. Ele receberá uma nova (GPT) para poder ser usado. Se havia partições nele, você ainda pode procurá-las em Recuperar partição depois.`,
      ok: 'Inicializar',
      confirm: true,
    });
    if (v) await runJob('Inicializando o disco', '/api/tools/init', { disk_id: disk.id, confirm_text: v.confirm_text });
  }

  async function createPartition(disk, gap) {
    const unit = PM.unitBytes(disk);
    const max = Math.max(1, Math.floor(gap.size_bytes / unit));
    const letters = await letterOptions();
    const v = await ask({
      title: 'Criar partição',
      ok: 'Criar',
      fields: [
        { id: 'size', label: `Tamanho (${PM.unitName(disk)})`, type: 'number', value: max, max, hint: `Máximo: ${formatBytes(gap.size_bytes)}` },
        { id: 'filesystem', label: 'Formato', options: FORMATS, value: 'ntfs' },
        { id: 'label', label: 'Nome', value: 'Dados', maxLength: 32 },
        { id: 'letter', label: 'Letra', options: [['', 'Automática'], ...letters, ['none', 'Sem letra']], value: '' },
      ],
      check: (x) => (Number(x.size) >= 1 && Number(x.size) <= max ? '' : `O tamanho deve ficar entre 1 e ${max} ${PM.unitName(disk)}.`),
    });
    if (!v) return;
    await runJob('Criando partição', '/api/tools/create', {
      disk_id: disk.id,
      start_lba: gap.start_lba,
      size_bytes: Number(v.size) >= max ? 0 : Math.round(Number(v.size) * unit),
      filesystem: v.filesystem,
      label: v.label,
      letter: v.letter,
    });
  }

  async function formatPartition(disk, part) {
    const v = await ask({
      title: 'Formatar partição',
      danger: true,
      text: `Todos os arquivos de ${partDisplayName(part)} (${formatBytes(part.size_bytes)}) serão apagados.`,
      ok: 'Formatar',
      confirm: true,
      fields: [
        { id: 'filesystem', label: 'Formato', options: FORMATS, value: ['ntfs', 'exfat', 'fat32'].includes(part.filesystem) ? part.filesystem : 'ntfs' },
        { id: 'label', label: 'Nome', value: part.label || '', maxLength: 32 },
        { id: 'full', label: 'Formatação completa: confere a superfície do disco inteiro (demora)', type: 'checkbox' },
      ],
    });
    if (v) await runJob('Formatando', '/api/tools/format', Object.assign({ disk_id: disk.id, partition_id: part.id }, v));
  }

  async function deletePartition(disk, part) {
    const v = await ask({
      title: 'Apagar partição',
      danger: true,
      text: `A partição ${partDisplayName(part)} (${formatBytes(part.size_bytes)}) e todos os arquivos dela deixarão de existir. O espaço fica livre.`,
      ok: 'Apagar',
      confirm: true,
    });
    if (v && await runJob('Apagando partição', '/api/tools/delete', { disk_id: disk.id, partition_id: part.id, confirm_text: v.confirm_text })) {
      select(disk.id);
    }
  }

  async function changeLetter(disk, part) {
    const letters = await letterOptions();
    const v = await ask({
      title: 'Trocar letra',
      text: `Programas instalados em ${partDisplayName(part)} e atalhos para ela podem parar de funcionar com a letra nova.`,
      ok: 'Trocar',
      fields: [{ id: 'letter', label: 'Nova letra', options: [...letters, ['none', 'Sem letra (esconder)']] }],
    });
    if (v) await runJob('Trocando a letra', '/api/tools/letter', { disk_id: disk.id, partition_id: part.id, letter: v.letter }, { quiet: true });
  }

  async function changeLabel(disk, part) {
    const v = await ask({
      title: 'Trocar nome',
      ok: 'Trocar',
      fields: [{ id: 'label', label: 'Novo nome', value: part.label || '', maxLength: 32 }],
    });
    if (v) await runJob('Trocando o nome', '/api/tools/label', { disk_id: disk.id, partition_id: part.id, label: v.label }, { quiet: true });
  }

  async function convertDisk(disk) {
    const system = disk.partitions.some((p) => p.is_active_os);
    const v = await ask({
      title: 'Converter de MBR para GPT',
      danger: true,
      text: system
        ? 'Este é o disco do Windows. Depois da conversão, o computador só liga se a placa-mãe estiver em modo UEFI: ao reiniciar, entre na BIOS e troque Legacy/CSM por UEFI. Se o computador for antigo e não tiver UEFI, não converta. Faça backup antes.'
        : 'Os arquivos continuam no lugar; só a tabela de partições muda. Computadores muito antigos podem não abrir discos GPT. Faça backup do que for importante.',
      ok: 'Converter',
      confirm: true,
    });
    if (v) await runJob('Convertendo para GPT', '/api/tools/convert', { disk_id: disk.id, confirm_text: v.confirm_text });
  }

  function openPlanner(tab, part) {
    showView('resize');
    PM.setActiveTab(tab);
    const sel = el(`${tab}-partition`);
    if (Array.from(sel.options).some((o) => o.value === part.id)) {
      sel.value = part.id;
      sel.dispatchEvent(new Event('change'));
    }
  }

  // --- More space ---

  let grow = null;

  function spaceTargets() {
    const out = [];
    for (const d of state.disks) {
      for (const p of topLevelPartitions(d)) if (p.filesystem === 'ntfs' && PM.isUserPartition(p)) out.push([d, p]);
    }
    return out.sort((a, b) => Number(b[1].is_active_os) - Number(a[1].is_active_os));
  }

  function spaceTarget() {
    const [diskId, partId] = el('space-target').value.split('|');
    const disk = state.disks.find((d) => d.id === diskId);
    return { disk, part: disk && disk.partitions.find((p) => p.id === partId) };
  }

  function renderSpace() {
    el('nav-space-label').textContent = spaceLabel();
    fillSelect(el('space-target'), spaceTargets().map(([d, p]) => [`${d.id}|${p.id}`, `${partDisplayName(p)} — ${formatBytes(p.size_bytes)}`]));
    if (state.view === 'space') void loadGrow();
  }

  async function loadGrow() {
    const { disk, part } = spaceTarget();
    el('btn-space-go').disabled = !part;
    if (!part) return;
    el('space-now').textContent = part.used_known
      ? `${partDisplayName(part)} tem ${formatBytes(part.size_bytes)}, com ${formatBytes(part.free_bytes)} livres.`
      : `${partDisplayName(part)} tem ${formatBytes(part.size_bytes)}.`;
    try {
      grow = await apiFetch(`/api/grow/options?disk_id=${encodeURIComponent(disk.id)}&partition_id=${encodeURIComponent(part.id)}`);
    } catch (err) {
      showToast(err.message, 'error');
      return;
    }
    const options = [['', 'O melhor lugar (automático)']];
    for (const d of grow.donors) options.push([d.id, `${d.name} — ${formatBytes(d.available)} sobrando`]);
    fillSelect(el('space-donor'), options);
    syncGrow();
  }

  function syncGrow() {
    const { disk } = spaceTarget();
    if (!disk || !grow) return;
    const unit = PM.unitBytes(disk);
    const donor = grow.donors.find((d) => d.id === el('space-donor').value);
    const most = donor ? donor.available : Math.max(0, ...grow.donors.map((d) => d.available));
    const max = Math.floor((grow.free + most) / unit);
    el('space-unit').textContent = PM.unitName(disk);
    el('space-max').textContent = `Máximo: ${max} ${PM.unitName(disk)}`;
    for (const id of ['space-slider', 'space-amount']) {
      el(id).max = String(Math.max(1, max));
      el(id).value = String(Math.min(Math.max(1, Number(el(id).value) || 1), Math.max(1, max)));
    }
    const none = el('space-none');
    none.classList.toggle('hidden', max >= 1);
    none.textContent = 'Não sobra espaço neste disco. Você pode apagar arquivos grandes (veja o que está ocupando) ou clonar para um disco maior.';
    el('btn-space-go').disabled = max < 1;
  }

  async function planGrow() {
    const { disk, part } = spaceTarget();
    if (!part || state.busy) return;
    const btn = el('btn-space-go');
    btn.disabled = true;
    btn.textContent = 'Calculando...';
    try {
      const plan = await post('/api/plan/grow', {
        disk_id: disk.id,
        partition_id: part.id,
        amount_bytes: Math.max(1, Math.floor(Number(el('space-amount').value) || 1)) * PM.unitBytes(disk),
        donor_id: el('space-donor').value,
      });
      state.activeDiskId = disk.id;
      state.currentPlan = plan;
      PM.renderPlan(plan);
      layoutViews();
      el('plan-panel').scrollIntoView({ behavior: 'smooth' });
    } catch (err) {
      state.currentPlan = null;
      layoutViews();
      showResult('', err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = 'Ver como vai ficar';
    }
  }

  // --- Clone ---

  let previewSeq = 0;
  const cloneKind = () => document.querySelector('input[name="clone-kind"]:checked').value;

  function renderClone() {
    const whole = cloneKind() === 'disk';
    const src = [];
    for (const d of state.disks) {
      if (whole) {
        if (d.partitions.length) src.push([d.id, `Disco ${d.disk_number} — ${diskName(d)}`]);
      } else {
        for (const p of topLevelPartitions(d)) if (!p.is_extended) src.push([`${d.id}|${p.id}`, `${partDisplayName(p)} — ${formatBytes(p.size_bytes)} (Disco ${d.disk_number})`]);
      }
    }
    fillSelect(el('clone-source'), src);
    const from = el('clone-source').value.split('|')[0];
    const dst = [];
    for (const d of state.disks) {
      if (whole) {
        if (d.id !== from && !d.partitions.some((p) => p.is_active_os)) dst.push([d.id, `Disco ${d.disk_number} — ${diskName(d)}`]);
      } else {
        for (const g of usable(d)) dst.push([`${d.id}|${g.start_lba}`, `${formatBytes(g.size_bytes)} livres no Disco ${d.disk_number} — ${d.model || ''}`]);
      }
    }
    if (!dst.length) dst.push(['', whole ? 'Conecte outro disco e clique em Atualizar discos' : 'Nenhum espaço livre: apague ou diminua uma partição']);
    fillSelect(el('clone-target'), dst);
  }

  function cloneRequest() {
    const [srcDisk, partId] = el('clone-source').value.split('|');
    const [dstDisk, start] = el('clone-target').value.split('|');
    return {
      source_disk_id: srcDisk,
      target_disk_id: dstDisk,
      partition_id: partId || '',
      start_lba: Number(start) || 0,
      use_all: el('clone-all').checked,
      verify: el('clone-verify').checked,
    };
  }

  async function previewClone() {
    const seq = ++previewSeq;
    const req = cloneRequest();
    const box = el('clone-preview');
    const problem = el('clone-error');
    el('btn-clone').disabled = true;
    problem.classList.add('hidden');
    box.classList.add('hidden');
    if (state.view !== 'clone' || !req.source_disk_id || !req.target_disk_id) return;
    let pv;
    try {
      pv = await post('/api/clone/preview', req);
    } catch (err) {
      if (seq !== previewSeq) return;
      clearNode(problem);
      problem.appendChild(makeEl('span', '', err.message));
      const small = err.data && err.data.shrink_partition_id;
      if (small) {
        const disk = state.disks.find((d) => d.id === req.source_disk_id);
        const part = disk && disk.partitions.find((p) => p.id === small);
        if (part) {
          problem.appendChild(button('Diminuir a partição...', 'btn-outline btn-sm', () => {
            state.activeDiskId = disk.id;
            PM.renderAll(false, false);
            openPlanner('resize', part);
          }));
        }
      }
      problem.classList.remove('hidden');
      return;
    }
    if (seq !== previewSeq) return;
    const src = state.disks.find((d) => d.id === req.source_disk_id);
    const dst = state.disks.find((d) => d.id === req.target_disk_id);
    PM.renderDiskMap(el('clone-map-src'), src, { compact: true });
    PM.renderDiskMap(el('clone-map-dst'), clonedDisk(src, dst, pv, Boolean(req.partition_id)), { compact: true });
    const notes = el('clone-notes');
    clearNode(notes);
    const note = (text, warning) => notes.appendChild(makeEl('li', `note-item${warning ? ' warning' : ''}`, text));
    note(`Serão copiados cerca de ${formatBytes(pv.copy_bytes)}. O computador pode ser usado durante a cópia, mas o que mudar depois do início não vai para o clone.`);
    if (!req.partition_id) note(`Tudo o que está em ${diskName(dst)} será apagado.`, true);
    if (pv.bootable) note('No final, o clone fica desligado no Windows. Desligue o computador, tire o disco antigo e ligue só com o novo.', true);
    for (const w of pv.warnings || []) note(w, true);
    box.classList.remove('hidden');
    el('btn-clone').disabled = state.mode !== 'physical';
  }

  // clonedDisk is dst as it will look after the copy.
  function clonedDisk(src, dst, pv, single) {
    const sector = dst.logical_sector_size || 512;
    const parts = pv.parts.map((c) => Object.assign({}, c.source, {
      start_lba: c.target.start_lba,
      end_lba: c.target.end_lba,
      size_bytes: (c.target.end_lba - c.target.start_lba + 1) * sector,
    }));
    if (single) parts.push(...dst.partitions);
    parts.sort((a, b) => a.start_lba - b.start_lba);
    const gaps = [];
    let next = parts.length ? Math.min(2048, parts[0].start_lba) : 2048;
    const gap = (from, to) => {
      if ((to - from) * sector >= 2 * ONE_MIB) gaps.push({ start_lba: from, end_lba: to - 1, size_bytes: (to - from) * sector, before_partition_id: 'x' });
    };
    for (const p of parts.filter((x) => !x.is_logical)) {
      gap(next, p.start_lba);
      next = p.end_lba + 1;
    }
    gap(next, dst.total_sectors);
    return Object.assign({}, dst, { partitions: parts, gaps });
  }

  async function startClone() {
    const req = cloneRequest();
    const dst = state.disks.find((d) => d.id === req.target_disk_id);
    if (!dst) return;
    if (!req.partition_id) {
      const v = await ask({
        title: 'Clonar disco',
        danger: true,
        text: `O disco ${diskName(dst)} será TODO apagado e vai virar uma cópia do outro. Confira se é o disco certo.`,
        ok: 'Apagar o destino e clonar',
        confirm: true,
      });
      if (!v) return;
      req.confirm_text = v.confirm_text;
    }
    await runJob('Clonando', '/api/clone', req, { cancelable: true });
  }

  function openClone(disk, part) {
    document.querySelector(`input[name="clone-kind"][value="${part ? 'partition' : 'disk'}"]`).checked = true;
    renderClone();
    el('clone-source').value = part ? `${disk.id}|${part.id}` : disk.id;
    renderClone();
    showView('clone');
  }

  // --- Usage ---

  let usagePath = [];

  function renderUsageParts() {
    const options = [];
    for (const d of state.disks) for (const p of d.partitions) if (p.drive_letter) options.push([`${d.id}|${p.id}`, partDisplayName(p)]);
    options.sort((a, b) => Number(isActive(b[0])) - Number(isActive(a[0])));
    fillSelect(el('usage-part'), options);
    el('btn-usage').disabled = !options.length;
  }

  function isActive(value) {
    const w = windowsPartition();
    return Boolean(w) && value === `${w.disk.id}|${w.part.id}`;
  }

  async function measure() {
    const [diskId, partId] = el('usage-part').value.split('|');
    if (await runJob('Medindo', '/api/usage/scan', { disk_id: diskId, partition_id: partId }, { quiet: true, cancelable: true })) {
      await openFolder([]);
    }
  }

  function openUsage(part) {
    showView('usage');
    el('usage-part').value = `${state.activeDiskId}|${part.id}`;
    void measure();
  }

  async function openFolder(names) {
    const qs = new URLSearchParams(names.map((n) => ['in', n]));
    let r;
    try {
      r = await apiFetch(`/api/usage?${qs}`);
    } catch (err) {
      showToast(err.message, 'error');
      return;
    }
    usagePath = names;
    el('usage-empty').classList.add('hidden');
    el('usage-result').classList.remove('hidden');

    const crumbs = el('usage-crumbs');
    clearNode(crumbs);
    [null, ...names].forEach((n, i) => {
      if (i) crumbs.appendChild(makeEl('span', 'crumb-sep', '›'));
      crumbs.appendChild(button(n === null ? el('usage-part').selectedOptions[0].text : n, 'crumb', () => void openFolder(names.slice(0, i))));
    });
    crumbs.appendChild(makeEl('strong', 'mono', formatBytes(r.listing.size)));

    drawTreemap(r.listing);
    renderList(el('usage-list'), r.listing.items.slice(0, 200).map((it) => ({
      name: it.name,
      size: it.size,
      share: r.listing.size ? it.size / r.listing.size : 0,
      dir: it.is_dir,
      open: it.is_dir ? () => void openFolder([...names, it.name]) : null,
      path: joinPath(r.listing.path, it.name),
    })));
    const biggest = r.largest.length ? r.largest[0].size : 1;
    renderList(el('usage-files'), r.largest.map((f) => ({ name: f.path, size: f.size, share: f.size / biggest, path: f.path })));
    el('usage-note').textContent = r.denied
      ? `${r.denied} pastas protegidas não puderam ser medidas. Apague só o que você conhece: arquivos do Windows fazem falta.`
      : 'Apague só o que você conhece: arquivos do Windows fazem falta.';
  }

  const joinPath = (dir, name) => (/[\\/]$/.test(dir) ? dir + name : `${dir}${dir.includes('/') ? '/' : '\\'}${name}`);

  function renderList(box, rows) {
    clearNode(box);
    for (const r of rows) {
      const row = makeEl('div', 'usage-row');
      const name = makeEl(r.open ? 'button' : 'span', `usage-name${r.open ? ' link' : ''}`, r.name);
      name.dataset.raw = '1';
      name.title = r.name;
      if (r.open) name.addEventListener('click', r.open);
      row.appendChild(name);
      const track = makeEl('div', 'usage-share');
      const fill = makeEl('div', r.dir ? 'tile-dir' : 'tile-file');
      fill.style.width = `${(r.share * 100).toFixed(1)}%`;
      track.appendChild(fill);
      row.appendChild(track);
      row.appendChild(makeEl('span', 'usage-size mono', formatBytes(r.size)));
      row.appendChild(button('Mostrar', 'btn-outline btn-sm', async () => {
        try {
          await post('/api/usage/open', { path: r.path });
        } catch (err) {
          showToast(err.message, 'error');
        }
      }));
      box.appendChild(row);
    }
    if (!rows.length) box.appendChild(makeEl('div', 'empty-state', 'Pasta vazia.'));
  }

  // drawTreemap fills the box with tiles whose area is the size of each item (squarified layout).
  function drawTreemap(listing) {
    const box = el('usage-map');
    clearNode(box);
    const width = box.clientWidth;
    const height = box.clientHeight;
    if (!width || !listing.size) return;
    let items = listing.items.filter((i) => i.size > listing.size / 400).slice(0, 60);
    const rest = listing.size - items.reduce((a, i) => a + i.size, 0);
    if (rest > listing.size / 400) items = [...items, { name: 'Outros', size: rest, other: true }];
    const total = items.reduce((a, i) => a + i.size, 0);
    const areas = items.map((i) => (i.size / total) * width * height);

    let x = 0;
    let y = 0;
    let w = width;
    let h = height;
    let at = 0;
    const worst = (row, sum, side) => Math.max(...row.map((a) => Math.max((side * side * a) / (sum * sum), (sum * sum) / (side * side * a))));
    while (at < areas.length) {
      const side = Math.min(w, h);
      const row = [areas[at]];
      let sum = areas[at];
      while (at + row.length < areas.length) {
        const next = areas[at + row.length];
        if (worst([...row, next], sum + next, side) > worst(row, sum, side)) break;
        row.push(next);
        sum += next;
      }
      const thick = sum / side;
      let along = 0;
      row.forEach((a, k) => {
        const long = a / thick;
        if (w >= h) tile(items[at + k], x, y + along, thick, long);
        else tile(items[at + k], x + along, y, long, thick);
        along += long;
      });
      if (w >= h) {
        x += thick;
        w -= thick;
      } else {
        y += thick;
        h -= thick;
      }
      at += row.length;
    }

    function tile(item, left, top, tw, th) {
      const kind = item.is_dir ? 'tile-dir' : item.other ? 'tile-other' : 'tile-file';
      const t = makeEl('div', `tile ${kind}`);
      t.style.left = `${left}px`;
      t.style.top = `${top}px`;
      t.style.width = `${Math.max(0, tw - 2)}px`;
      t.style.height = `${Math.max(0, th - 2)}px`;
      if (tw > 70 && th > 24) {
        const name = makeEl('span', 'tile-name', item.name);
        if (!item.other) name.dataset.raw = '1';
        t.appendChild(name);
        if (th > 42) t.appendChild(makeEl('span', 'tile-size', formatBytes(item.size)));
      }
      const share = `${Math.round((item.size / listing.size) * 100)}%`;
      PM.attachTooltip(t, { title: item.name, rows: [['Tamanho', formatBytes(item.size)], ['Parte desta pasta', share]] });
      if (item.is_dir) t.addEventListener('click', () => void openFolder([...usagePath, item.name]));
      box.appendChild(t);
    }
  }

  // --- Recovery ---

  function renderRecover() {
    fillSelect(el('recover-disk'), state.disks.map((d) => [d.id, `Disco ${d.disk_number} — ${diskName(d)}`]));
  }

  async function loadLost() {
    const id = el('recover-disk').value;
    if (!id) return;
    const { found } = await apiFetch(`/api/lost?disk_id=${encodeURIComponent(id)}`);
    const box = el('lost-list');
    clearNode(box);
    const disk = state.disks.find((d) => d.id === id);
    for (const l of found) {
      const back = disk.partitions.some((p) => p.start_lba <= l.end_lba && p.end_lba >= l.start_lba);
      const row = makeEl('div', 'usage-row lost-row');
      row.appendChild(makeEl('strong', '', l.label || 'Sem nome'));
      row.appendChild(makeEl('span', '', PM.FS_LABELS[l.filesystem] || l.filesystem));
      row.appendChild(makeEl('span', 'mono', formatBytes(l.size_bytes)));
      const b = button(back ? 'Recuperada' : 'Recuperar', 'btn-primary btn-sm', async () => {
        await runJob('Recuperando', '/api/tools/restore', { disk_id: id, start_lba: l.start_lba });
        await loadLost();
      });
      b.disabled = back;
      row.appendChild(b);
      box.appendChild(row);
    }
  }

  async function scanLost() {
    const ok = await runJob('Procurando partições apagadas', '/api/lost/scan', { disk_id: el('recover-disk').value }, { quiet: true, cancelable: true });
    await loadLost();
    if (ok && !el('lost-list').children.length) {
      el('lost-list').appendChild(makeEl('div', 'empty-state', 'Nenhuma partição apagada foi encontrada nos espaços livres deste disco.'));
    }
  }

  // --- Settings and updates ---

  let settings = { language: '', check_updates: true };

  async function saveSettings() {
    settings = await post('/api/settings', { language: el('set-language').value, check_updates: el('set-updates').checked });
    window.I18N.setLanguage(settings.language);
    ping();
    PM.renderAll(false, false);
  }

  async function checkUpdate(loud) {
    const status = el('update-status');
    if (loud) status.textContent = 'Procurando...';
    try {
      const r = await apiFetch('/api/update');
      const has = Boolean(r.release);
      el('btn-update').classList.toggle('hidden', !has);
      if (has) el('update-label').textContent = `Atualizar para ${r.release.version}`;
      status.textContent = has ? `A versão ${r.release.version} está disponível.` : 'Você já tem a versão mais nova.';
    } catch (err) {
      if (loud) status.textContent = err.message;
    }
  }

  async function installUpdate() {
    const v = await ask({
      title: 'Atualizar o Partition Manual',
      text: 'O programa baixa a versão nova, confere o arquivo, fecha e abre de novo atualizado.',
      ok: 'Atualizar',
    });
    if (v) await runJob('Atualizando', '/api/update/install', {}, { cancelable: true });
  }

  // --- Start ---

  function ping() {
    void apiFetch(`/api/ping?lang=${window.I18N.language()}`).catch(() => { /* closing */ });
  }

  PM.onRender = () => {
    renderDisks();
    renderSpace();
    renderClone();
    renderUsageParts();
    renderRecover();
    layoutViews();
    if (state.view === 'clone') void previewClone();
  };

  document.addEventListener('DOMContentLoaded', async () => {
    for (const n of document.querySelectorAll('.nav-item[data-view]')) n.addEventListener('click', () => showView(n.dataset.view));
    el('job-close').addEventListener('click', () => el('job-modal').classList.add('hidden'));
    el('job-cancel').addEventListener('click', () => {
      el('job-cancel').disabled = true;
      void post(`/api/jobs/${encodeURIComponent(jobId)}/cancel`, {}).catch(() => { /* already over */ });
    });

    el('space-target').addEventListener('change', () => void loadGrow());
    el('space-donor').addEventListener('change', syncGrow);
    el('space-slider').addEventListener('input', () => { el('space-amount').value = el('space-slider').value; });
    el('space-amount').addEventListener('input', () => { el('space-slider').value = el('space-amount').value; });
    el('space-amount').addEventListener('change', syncGrow);
    el('btn-space-go').addEventListener('click', () => void planGrow());
    el('btn-space-usage').addEventListener('click', () => {
      const { disk, part } = spaceTarget();
      if (!part || !part.drive_letter) return;
      state.activeDiskId = disk.id;
      openUsage(part);
    });

    for (const r of document.querySelectorAll('input[name="clone-kind"]')) r.addEventListener('change', () => { renderClone(); void previewClone(); });
    el('clone-source').addEventListener('change', () => { renderClone(); void previewClone(); });
    for (const id of ['clone-target', 'clone-all']) el(id).addEventListener('change', () => void previewClone());
    el('btn-clone').addEventListener('click', () => void startClone());

    el('btn-usage').addEventListener('click', () => void measure());
    const tab = (files) => {
      el('usage-tab-files').classList.toggle('active', files);
      el('usage-tab-folders').classList.toggle('active', !files);
      el('usage-files').classList.toggle('hidden', !files);
      el('usage-folders').classList.toggle('hidden', files);
    };
    el('usage-tab-files').addEventListener('click', () => tab(true));
    el('usage-tab-folders').addEventListener('click', () => { tab(false); void openFolder(usagePath); });
    let resizing;
    window.addEventListener('resize', () => {
      clearTimeout(resizing);
      resizing = setTimeout(() => {
        if (state.view === 'usage' && !el('usage-result').classList.contains('hidden')) void openFolder(usagePath);
      }, 200);
    });

    el('btn-lost-scan').addEventListener('click', () => void scanLost());
    el('recover-disk').addEventListener('change', () => void loadLost());

    el('set-language').addEventListener('change', () => void saveSettings());
    el('set-updates').addEventListener('change', () => void saveSettings());
    el('btn-check-update').addEventListener('click', () => void checkUpdate(true));
    el('btn-update').addEventListener('click', () => void installUpdate());

    // A program, not a page: no browser menu and no dropping files on it.
    document.addEventListener('contextmenu', (ev) => {
      if (!/^(INPUT|TEXTAREA|PRE|CODE)$/.test(ev.target.tagName)) ev.preventDefault();
    });
    for (const type of ['dragover', 'drop']) document.addEventListener(type, (ev) => ev.preventDefault());

    // Tells the program that somebody is there; it closes by itself when nobody is.
    setInterval(ping, 20000);

    try {
      settings = await apiFetch('/api/settings');
      window.I18N.setLanguage(settings.language);
      el('set-language').value = settings.language;
      el('set-updates').checked = settings.check_updates;
    } catch (_) {
      window.I18N.setLanguage('');
    }
    ping();
    await PM.start;
    layoutViews();
    if (settings.check_updates && state.status && state.status.mode === 'physical') void checkUpdate(false);
  });
})();
