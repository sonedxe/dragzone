/* DragZone desktop UI logic. No external dependencies. */
(() => {
  'use strict';

  const $ = (id) => document.getElementById(id);
  const api = () => (window.go && window.go.main && window.go.main.App) || null;
  const rt = () => window.runtime || null;

  const SVG_NS = 'http://www.w3.org/2000/svg';
  const TERMINAL = new Set(['done', 'failed', 'cancelled', 'rejected']);

  const S = {
    info: null,
    device: null,
    status: null,
    config: null,
    peers: [],
    trusted: [],
    offers: new Map(),
    prompts: new Map(),
    transfers: new Map(),
    order: [],
    selectedPeerId: null,
    platform: 'darwin',
    modal: null, // 'settings' | 'troubleshoot' | null
    modalEl: null,
    promptKey: null,
    promptData: null,
    promptRefs: null,
    activeViews: new Map(),
    lastRecentDay: '',
    lastRecentRender: 0,
    fatal: false,
    update: { info: null, progress: null, dismissed: false, busy: false, error: null, installMsg: null, checking: false, checkError: null },
  };

  // ---------------------------------------------------------------------------
  // Tiny DOM helpers (all untrusted strings go through text nodes)
  // ---------------------------------------------------------------------------
  function el(tag, props, ...children) {
    const node = document.createElement(tag);
    if (props) {
      for (const [k, v] of Object.entries(props)) {
        if (v == null || v === false) continue;
        if (k === 'class') node.className = v;
        else if (k === 'text') node.textContent = v;
        else if (k === 'dataset') Object.assign(node.dataset, v);
        else if (k === 'style') Object.assign(node.style, v);
        else if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
        else if (v === true) node.setAttribute(k, '');
        else node.setAttribute(k, String(v));
      }
    }
    append(node, children);
    return node;
  }

  function append(node, children) {
    for (const c of children) {
      if (c == null || c === false) continue;
      if (Array.isArray(c)) append(node, c);
      else if (c instanceof Node) node.appendChild(c);
      else node.appendChild(document.createTextNode(String(c)));
    }
  }

  function icon(name, cls) {
    const svg = document.createElementNS(SVG_NS, 'svg');
    svg.setAttribute('class', 'icon' + (cls ? ' ' + cls : ''));
    svg.setAttribute('aria-hidden', 'true');
    const use = document.createElementNS(SVG_NS, 'use');
    use.setAttribute('href', '#i-' + name);
    svg.appendChild(use);
    return svg;
  }

  function errText(e) {
    if (e == null) return 'Unknown error';
    if (typeof e === 'string') return e;
    if (e.message) return e.message;
    try { return JSON.stringify(e); } catch (_) { return String(e); }
  }

  // ---------------------------------------------------------------------------
  // Formatting
  // ---------------------------------------------------------------------------
  function formatBytes(n) {
    if (n == null || isNaN(n)) return '—';
    if (n < 1024) return `${Math.max(0, Math.round(n))} B`;
    const units = ['KB', 'MB', 'GB', 'TB'];
    let v = n, i = -1;
    do { v /= 1024; i++; } while (v >= 1024 && i < units.length - 1);
    const digits = v >= 100 ? 0 : v >= 10 ? 1 : 2;
    return `${v.toFixed(digits)} ${units[i]}`;
  }

  function formatSpeed(bps) {
    if (!bps || bps < 1) return '';
    return formatBytes(bps) + '/s';
  }

  function formatEta(sec) {
    if (!isFinite(sec) || sec <= 0) return '';
    if (sec < 1) return '<1s';
    const s = Math.ceil(sec);
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60), r = s % 60;
    if (m < 60) return r ? `${m}m ${r}s` : `${m}m`;
    const h = Math.floor(m / 60), rm = m % 60;
    return rm ? `${h}h ${rm}m` : `${h}h`;
  }

  function formatWhen(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    const t = d.getTime();
    if (isNaN(t)) return '';
    const now = new Date();
    const diff = Math.max(0, now.getTime() - t) / 1000;
    const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
    if (sameDay) {
      if (diff < 8) return 'just now';
      if (diff < 60) return `${Math.floor(diff)}s ago`;
      if (diff < 3600) return `${Math.floor(diff / 60)} min ago`;
      return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
    }
    const yest = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
    if (d.getFullYear() === yest.getFullYear() && d.getMonth() === yest.getMonth() && d.getDate() === yest.getDate()) return 'yesterday';
    const opts = { month: 'short', day: 'numeric' };
    if (d.getFullYear() !== now.getFullYear()) opts.year = 'numeric';
    return d.toLocaleDateString(undefined, opts);
  }

  function formatCountdown(ms) {
    if (ms <= 0) return '0:00';
    const s = Math.ceil(ms / 1000);
    return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
  }

  function shortFp(id) {
    const s = String(id || '').toUpperCase();
    return s.length >= 8 ? `${s.slice(0, 4)}-${s.slice(4, 8)}` : s;
  }

  function platformLabel(p) {
    switch (p) {
      case 'macos': return 'Mac';
      case 'windows': return 'Windows';
      case 'linux': return 'Linux';
      case 'android': return 'Android';
      case 'ios': return 'iPhone / iPad';
      default: return p ? p.charAt(0).toUpperCase() + p.slice(1) : 'Device';
    }
  }

  function platformIcon(p) {
    switch (p) {
      case 'android':
      case 'ios': return 'phone';
      case 'windows': return 'windows';
      case 'linux': return 'laptop';
      case 'macos': return 'laptop';
      default: return 'laptop';
    }
  }

  function platformClass(p) {
    return ['macos', 'windows', 'linux', 'android', 'ios'].includes(p) ? `plat-${p}` : 'plat-generic';
  }

  function avatar(p, cls) {
    return el('div', { class: `avatar ${platformClass(p)} ${cls || ''}`.trim() }, icon(platformIcon(p)));
  }

  function prettyFolder(path) {
    if (!path) return 'your download folder';
    const norm = path.replace(/\\/g, '/').replace(/\/+$/, '');
    const idx = norm.indexOf('/Documents/DragZone');
    if (idx >= 0) return 'Documents/DragZone';
    const parts = norm.split('/').filter(Boolean);
    return parts.slice(-2).join('/') || norm;
  }

  // ---------------------------------------------------------------------------
  // File type presentation
  // ---------------------------------------------------------------------------
  const FILE_TYPES = [
    { cls: 'ft-doc', icon: 'doc', label: 'Document', exts: ['pdf', 'doc', 'docx', 'txt', 'md', 'rtf', 'pages', 'odt', 'xls', 'xlsx', 'csv', 'ppt', 'pptx', 'key', 'numbers', 'epub'] },
    { cls: 'ft-archive', icon: 'archive', label: 'Archive', exts: ['zip', 'rar', '7z', 'tar', 'gz', 'bz2', 'xz', 'tgz', 'dmg', 'iso', 'pkg', 'msi', 'deb', 'rpm'] },
    { cls: 'ft-image', icon: 'image', label: 'Image', exts: ['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'heic', 'heif', 'tif', 'tiff', 'bmp', 'psd', 'ai', 'raw', 'cr2', 'nef'] },
    { cls: 'ft-video', icon: 'video', label: 'Video', exts: ['mp4', 'mov', 'mkv', 'avi', 'webm', 'm4v', 'wmv', 'flv', 'mpg', 'mpeg', 'braw'] },
    { cls: 'ft-audio', icon: 'audio', label: 'Audio', exts: ['mp3', 'wav', 'flac', 'aac', 'm4a', 'ogg', 'aiff', 'opus', 'wma'] },
    { cls: 'ft-cube', icon: 'cube', label: '3D model', exts: ['glb', 'gltf', 'fbx', 'obj', 'blend', 'stl', '3ds', 'dae', 'usdz', 'ply', 'c4d'] },
    { cls: 'ft-code', icon: 'code', label: 'Code', exts: ['js', 'ts', 'jsx', 'tsx', 'go', 'rs', 'py', 'rb', 'java', 'kt', 'swift', 'c', 'h', 'cpp', 'hpp', 'cs', 'html', 'css', 'scss', 'json', 'xml', 'yml', 'yaml', 'sh', 'zsh', 'sql', 'toml'] },
  ];

  function fileInfo(name) {
    const s = String(name || '');
    const i = s.lastIndexOf('.');
    const ext = i > 0 ? s.slice(i + 1).toLowerCase() : '';
    for (const ft of FILE_TYPES) {
      if (ft.exts.includes(ext)) return ft;
    }
    return { cls: 'ft-file', icon: 'file', label: ext ? `${ext.toUpperCase()} file` : 'File' };
  }

  function fileTile(name, cls) {
    const fi = fileInfo(name);
    return el('div', { class: `file-tile ${fi.cls} ${cls || ''}`.trim() }, icon(fi.icon));
  }

  // ---------------------------------------------------------------------------
  // Toasts
  // ---------------------------------------------------------------------------
  let toastCount = 0;

  function toast(kind, title, message, opts) {
    const root = $('toastRoot');
    if (!root) return;
    const o = opts || {};
    const iconName = { success: 'check-circle', error: 'x-circle', warn: 'alert', info: 'info' }[kind] || 'info';
    const node = el('div', { class: `toast ${kind}`, role: kind === 'error' ? 'alert' : 'status' },
      el('div', { class: 'toast-icon' }, icon(iconName)),
      el('div', { class: 'toast-body' },
        el('div', { class: 'toast-title', text: title }),
        message ? el('div', { class: 'toast-msg', text: message }) : null,
        o.action ? el('div', { class: 'toast-action' }, el('button', {
          type: 'button', text: o.action.label,
          onclick: () => { dismiss(); o.action.onClick(); },
        })) : null,
      ),
      el('button', { class: 'icon-btn toast-close', type: 'button', 'aria-label': 'Dismiss notification', onclick: () => dismiss() }, icon('x')),
    );
    let timer = null;
    const dismiss = () => {
      if (!node.isConnected) return;
      if (timer) clearTimeout(timer);
      node.classList.add('leaving');
      setTimeout(() => node.remove(), 190);
    };
    node.addEventListener('mouseenter', () => { if (timer) { clearTimeout(timer); timer = null; } });
    node.addEventListener('mouseleave', () => { if (!node.classList.contains('leaving')) timer = setTimeout(dismiss, 2500); });
    root.appendChild(node);
    toastCount++;
    while (root.children.length > 3) root.firstElementChild.remove();
    timer = setTimeout(dismiss, o.duration || (kind === 'error' ? 8000 : 5200));
  }

  // ---------------------------------------------------------------------------
  // Peer selection
  // ---------------------------------------------------------------------------
  function reachablePeers() {
    return S.peers.filter((p) => p.reachable);
  }

  function pickDefaultPeer() {
    const cur = S.peers.find((p) => p.id === S.selectedPeerId);
    if (cur && cur.reachable) return cur.id;
    const r = reachablePeers();
    if (!r.length) return null;
    r.sort((a, b) => (Number(b.trusted) - Number(a.trusted)) || a.name.localeCompare(b.name));
    return r[0].id;
  }

  function ensureSelection() {
    S.selectedPeerId = pickDefaultPeer();
  }

  function selectedPeer() {
    const p = S.peers.find((x) => x.id === S.selectedPeerId);
    return p && p.reachable ? p : null;
  }

  function selectPeer(id) {
    S.selectedPeerId = id;
    renderPeers();
    renderDropzone();
  }

  // ---------------------------------------------------------------------------
  // Header & device card
  // ---------------------------------------------------------------------------
  function renderHeader() {
    const st = S.status;
    const dot = $('statusDot');
    const txt = $('statusText');
    const pill = $('statusPill');
    if (!st) { txt.textContent = 'Starting…'; return; }
    dot.className = 'dot';
    if (!st.listening) {
      dot.classList.add('err');
      txt.textContent = 'Not listening';
      pill.title = 'DragZone is not accepting connections';
      return;
    }
    const d = st.discovery || {};
    const mdnsBad = d.mdns_enabled && (!d.mdns_advertised || !d.mdns_browsing);
    const udpBad = d.udp_enabled && !d.udp_listening;
    const limited = (mdnsBad && udpBad) || (mdnsBad && !d.udp_enabled) || (udpBad && !d.mdns_enabled);
    if (limited) {
      dot.classList.add('warn');
      txt.textContent = 'Ready · limited discovery';
      pill.title = 'Listening on ' + (st.primary_address || ('port ' + st.port)) + ' — discovery may be restricted. Click to copy address.';
    } else {
      dot.classList.add('ready');
      txt.textContent = 'Ready to receive';
      pill.title = 'Listening on ' + (st.primary_address || ('port ' + st.port)) + ' — click to copy the address';
    }
  }

  function copyText(text, okTitle, okMsg) {
    const a = api();
    if (!a) return;
    a.CopyText(text);
    toast('success', okTitle || 'Copied', okMsg || text, { duration: 2600 });
  }

  function renderDeviceCard() {
    if (!S.device || !S.config) return;
    const nameEl = $('deviceName');
    nameEl.textContent = S.config.device_name;
    nameEl.title = S.config.device_name;
    $('deviceMeta').textContent = `${platformLabel(S.device.platform)} · ${S.device.short_id}`;
    const av = $('deviceAvatar');
    av.className = `avatar device-avatar ${platformClass(S.device.platform)}`;
    av.replaceChildren(icon(platformIcon(S.device.platform)));
    const addr = (S.status && (S.status.primary_address || (S.status.addresses && S.status.addresses[0]))) || '';
    const addrEl = $('deviceAddress');
    addrEl.textContent = addr || 'Not listening';
    addrEl.title = addr;
    $('btnCopyAddr').disabled = !addr;
    $('btnCopyAddr').dataset.addr = addr;
  }

  // ---------------------------------------------------------------------------
  // Peers
  // ---------------------------------------------------------------------------
  function peerStateInfo(p) {
    switch (p.state) {
      case 'ready': return { dot: 'ok', text: 'Ready to send' };
      case 'unverified': return { dot: 'warn', text: 'Not verified yet' };
      case 'unreachable': return { dot: 'err', text: p.last_error || 'Not reachable' };
      default: return { dot: '', text: 'Checking…' };
    }
  }

  function renderPeers() {
    const list = $('peerList');
    if (!list) return;
    const count = $('peerCount');
    count.hidden = S.peers.length === 0;
    count.textContent = String(S.peers.length);
    if (!S.peers.length) {
      list.replaceChildren(el('div', { class: 'peer-empty' },
        el('div', { class: 'radar' }, icon('wifi')),
        el('div', {}, 'Looking for devices on your network…'),
        el('div', { class: 'setting-help' }, 'Open DragZone on your other computer. It will appear here automatically.'),
      ));
      return;
    }
    list.replaceChildren(...S.peers.map(peerCard));
  }

  function peerCard(p) {
    const selected = p.id === S.selectedPeerId && p.reachable;
    const info = peerStateInfo(p);
    const meta = el('div', { class: 'peer-meta' },
      el('span', { class: `dot-mini ${info.dot}`.trim() }),
      el('span', { text: `${platformLabel(p.platform)} · ${info.text}` }),
    );
    let side;
    if (p.state === 'unverified') {
      side = el('div', { class: 'peer-side' },
        el('button', {
          class: 'verify-btn', type: 'button', title: `Verify ${p.name} with a pairing code`,
          onclick: (ev) => { ev.stopPropagation(); verifyPeer(p); },
        }, icon('shield-alert'), 'Verify'),
      );
    } else if (p.state === 'ready') {
      side = el('div', { class: 'peer-side' },
        el('span', { class: 'verified-badge', title: 'Verified device — identity confirmed by pairing' }, icon('shield-check'), 'Verified'),
      );
    } else if (p.state === 'checking') {
      side = el('div', { class: 'peer-side' }, el('div', { class: 'peer-spinner', 'aria-label': 'Checking connection' }));
    } else {
      side = el('div', { class: 'peer-side' },
        p.manual ? el('button', {
          class: 'peer-remove', type: 'button', title: 'Remove this manually added device',
          onclick: (ev) => { ev.stopPropagation(); removePeer(p); },
        }, 'Remove') : null,
      );
    }
    const card = el('div', {
      class: `peer-card dz-drop ${selected ? 'selected' : ''} ${p.reachable ? '' : 'unreachable'}`.trim(),
      role: 'listitem',
      tabindex: p.reachable ? '0' : '-1',
      'data-peer-drop': p.id,
      'aria-label': `${p.name}, ${platformLabel(p.platform)}, ${info.text}${selected ? ', selected' : ''}`,
      'aria-pressed': selected ? 'true' : 'false',
      title: `${p.name}\n${p.address || ''}\nFingerprint ${p.short_id}`,
      onclick: (ev) => {
        if (ev.target.closest('.verify-btn, .peer-remove')) return;
        if (p.reachable) selectPeer(p.id);
      },
      onkeydown: (ev) => {
        if (ev.target !== card) return;
        if ((ev.key === 'Enter' || ev.key === ' ') && p.reachable) { ev.preventDefault(); selectPeer(p.id); }
      },
    },
      avatar(p.platform, 'peer-avatar'),
      el('div', { class: 'peer-body' },
        el('div', { class: 'peer-name', text: p.name }),
        meta,
      ),
      side,
    );
    return card;
  }

  async function verifyPeer(p) {
    const a = api();
    if (!a) return;
    try {
      await a.StartPairing(p.id);
    } catch (e) {
      toast('error', `Couldn't start verification with ${p.name}`, errText(e));
    }
  }

  async function removePeer(p) {
    const a = api();
    if (!a) return;
    try { await a.RemovePeer(p.id); } catch (e) { toast('error', 'Couldn\'t remove device', errText(e)); }
  }

  function renderDropzone() {
    const dz = $('dropzone');
    const sub = $('dzSub');
    if (!dz || !sub) return;
    const target = selectedPeer();
    dz.classList.toggle('no-target', !target);
    if (target) {
      if (target.trusted) {
        sub.replaceChildren('to ', el('strong', { text: target.name }), ' · ', el('span', { class: 'verified-inline' }, icon('shield-check'), 'Verified device'));
      } else {
        sub.replaceChildren('to ', el('strong', { text: target.name }), ' · Unverified device');
      }
      return;
    }
    if (!S.peers.length) {
      sub.replaceChildren('Open DragZone on your other computer, or connect by address on the left.');
    } else {
      sub.replaceChildren('No nearby device is reachable right now — see Troubleshooting or connect by address.');
    }
  }

  // ---------------------------------------------------------------------------
  // Sending
  // ---------------------------------------------------------------------------
  async function sendPaths(paths, peer) {
    const a = api();
    if (!a) return;
    const list = Array.from(paths || []).filter(Boolean);
    if (!list.length) return;
    if (!peer) {
      toast('warn', 'No device selected', 'Pick a reachable device on the left, then drop or choose files again.');
      return;
    }
    if (!peer.reachable) {
      toast('warn', `${peer.name} isn't reachable right now`, 'Check that DragZone is open on both devices and that both are on the same network.');
      return;
    }
    try {
      await a.SendFiles(peer.id, list);
    } catch (e) {
      toast('error', `Couldn't send to ${peer.name}`, errText(e));
    }
  }

  async function onBrowse() {
    const a = api();
    if (!a) return;
    const target = selectedPeer();
    if (!target) {
      toast('warn', 'No device selected', S.peers.length
        ? 'None of the nearby devices are reachable right now. Check Troubleshooting or connect by address.'
        : 'Open DragZone on your other computer first, or connect by address on the left.');
      return;
    }
    let paths;
    try {
      paths = await a.PickFiles();
    } catch (e) {
      toast('error', 'Couldn\'t open the file picker', errText(e));
      return;
    }
    if (paths && paths.length) await sendPaths(paths, target);
  }

  function setupFileDrop() {
    const r = rt();
    if (!r || typeof r.OnFileDrop !== 'function') return;
    r.OnFileDrop((x, y, paths) => {
      if (!paths || !paths.length) return;
      const under = document.elementFromPoint(x, y);
      const peerEl = under && under.closest ? under.closest('[data-peer-drop]') : null;
      if (peerEl) {
        const id = peerEl.getAttribute('data-peer-drop');
        const peer = S.peers.find((p) => p.id === id);
        if (!peer) return;
        if (!peer.reachable) {
          toast('warn', `${peer.name} isn't reachable right now`, 'Check that DragZone is open on both devices and on the same network.');
          return;
        }
        selectPeer(peer.id);
        sendPaths(paths, peer);
        return;
      }
      const target = selectedPeer() || (reachablePeers().length === 1 ? reachablePeers()[0] : null);
      if (!target) {
        toast('warn', 'No device selected', S.peers.length
          ? 'Pick a reachable device on the left, then drop files again.'
          : 'Open DragZone on your other computer first, or connect by address on the left.');
        return;
      }
      if (target.id !== S.selectedPeerId) selectPeer(target.id);
      sendPaths(paths, target);
    }, true);
  }

  // ---------------------------------------------------------------------------
  // Transfers
  // ---------------------------------------------------------------------------
  function isActive(t) {
    return !!t && !TERMINAL.has(t.state) && t.state !== 'incoming';
  }

  function activeList() {
    const out = [];
    for (const id of S.order) {
      const t = S.transfers.get(id);
      if (isActive(t)) out.push(t);
    }
    return out;
  }

  function terminalList() {
    const out = [];
    for (const id of S.order) {
      const t = S.transfers.get(id);
      if (t && TERMINAL.has(t.state)) out.push(t);
    }
    return out;
  }

  function transferSubline(t) {
    const dir = t.direction === 'send' ? `Sending to ${t.peer_name}` : `Receiving from ${t.peer_name}`;
    const speed = formatSpeed(t.speed_bps);
    const eta = formatEta(t.eta_seconds);
    switch (t.state) {
      case 'queued':
        return t.detail ? `${dir} · ${t.detail}` : `${dir} · Queued · ${formatBytes(t.size)}`;
      case 'preparing': {
        const pct = t.size > 0 ? Math.min(99, Math.floor((t.bytes / t.size) * 100)) : 0;
        const label = t.detail || 'Preparing…';
        return t.size > 0 ? `${dir} · ${label} ${pct}% of ${formatBytes(t.size)}` : `${dir} · ${label}`;
      }
      case 'waiting':
        return t.detail || `Waiting for ${t.peer_name} to accept…`;
      case 'transferring': {
        let s = `${dir} · ${formatBytes(t.bytes)} of ${formatBytes(t.size)}`;
        if (speed) s += ` · ${speed}`;
        if (eta) s += ` · ${eta} left`;
        return s;
      }
      case 'verifying':
        return t.detail || `Verifying integrity on ${t.peer_name}…`;
      case 'interrupted':
        return t.detail || 'Connection interrupted — reconnecting…';
      default:
        return dir;
    }
  }

  function createActiveView(t) {
    const refs = {};
    refs.tile = fileTile(t.file_name);
    refs.name = el('div', { class: 'tc-name', text: t.file_name });
    refs.sub = el('div', { class: 'tc-sub-text', text: '' });
    refs.pct = el('div', { class: 'tc-pct', text: '' });
    refs.cancel = el('button', {
      class: 'icon-btn small tc-cancel', type: 'button', title: 'Cancel transfer', 'aria-label': `Cancel ${t.file_name}`,
      onclick: () => cancelTransfer(t.id),
    }, icon('x'));
    refs.bar = el('div', { class: 'tc-bar' });
    refs.track = el('div', { class: 'tc-track', role: 'progressbar', 'aria-valuemin': '0', 'aria-valuemax': '100', 'aria-label': `Transfer progress for ${t.file_name}` }, refs.bar);
    const root = el('div', { class: `transfer-card state-${t.state}`, dataset: { id: t.id } },
      el('div', { class: 'tc-top' },
        refs.tile,
        el('div', { class: 'tc-info' }, refs.name, el('div', { class: 'tc-sub' }, refs.sub)),
        el('div', { class: 'tc-right' }, refs.pct, refs.cancel),
      ),
      refs.track,
    );
    refs.root = root;
    return refs;
  }

  function updateActiveView(v, t) {
    const prevState = v.root.dataset.state;
    if (prevState !== t.state) {
      v.root.className = `transfer-card state-${t.state}`;
      v.root.dataset.state = t.state;
    }
    v.name.textContent = t.file_name;
    v.sub.textContent = transferSubline(t);
    const size = t.size || 0;
    const pct = size > 0 ? Math.max(0, Math.min(100, Math.floor((t.bytes / size) * 100))) : 0;
    const indeterminate = t.state === 'queued' || t.state === 'waiting';
    const showPct = t.state === 'preparing' || t.state === 'transferring' || t.state === 'interrupted';
    v.bar.classList.toggle('indeterminate', indeterminate);
    if (indeterminate) {
      v.bar.style.width = '';
      v.pct.style.visibility = 'hidden';
      v.pct.textContent = '';
      v.track.removeAttribute('aria-valuenow');
      v.track.setAttribute('aria-valuetext', t.state === 'queued' ? 'Queued' : (t.detail || 'Waiting for acceptance'));
    } else {
      const w = t.state === 'verifying' ? 100 : pct;
      v.bar.style.width = w + '%';
      if (showPct) {
        v.pct.style.visibility = 'visible';
        v.pct.textContent = pct + '%';
        v.track.setAttribute('aria-valuenow', String(pct));
        v.track.setAttribute('aria-valuetext', `${pct}%`);
      } else {
        v.pct.style.visibility = 'hidden';
        v.pct.textContent = '';
        v.track.removeAttribute('aria-valuenow');
        v.track.setAttribute('aria-valuetext', t.detail || t.state);
      }
    }
    v.pct.style.color = t.state === 'interrupted' ? 'var(--warn)' : '';
  }

  function makeActivePlaceholder() {
    return el('div', { class: 'active-empty' }, icon('upload'), el('span', { text: 'Nothing in flight. Drop a file above or browse to send one.' }));
  }

  function renderActive() {
    const list = $('activeList');
    if (!list) return;
    const items = activeList();
    const count = $('activeCount');
    count.hidden = items.length === 0;
    count.textContent = String(items.length);
    const keep = new Set(items.map((t) => t.id));
    for (const [id, v] of S.activeViews) {
      if (!keep.has(id)) { v.root.remove(); S.activeViews.delete(id); }
    }
    for (const t of items) {
      let v = S.activeViews.get(t.id);
      if (!v) { v = createActiveView(t); S.activeViews.set(t.id, v); }
      updateActiveView(v, t);
    }
    const desired = items.length
      ? items.map((t) => S.activeViews.get(t.id).root)
      : [makeActivePlaceholder()];
    // Keep DOM order in sync without recreating nodes (preserves focus/hover).
    for (let i = 0; i < desired.length; i++) {
      const node = desired[i];
      if (list.children[i] !== node) list.insertBefore(node, list.children[i] || null);
    }
    while (list.children.length > desired.length) list.lastElementChild.remove();
  }

  function terminalDisplay(t) {
    const received = t.direction === 'receive';
    switch (t.state) {
      case 'done': {
        const name = received && t.saved_name ? t.saved_name : t.file_name;
        let status = received ? 'Saved · verified' : 'Delivered · verified';
        if (t.saved_name && t.saved_name !== t.file_name) status += ` as ${t.saved_name}`;
        return { icon: 'check-circle', cls: 'ok', name, status, statusCls: 'ok-text' };
      }
      case 'failed':
        return { icon: 'x-circle', cls: 'fail', name: t.file_name, status: t.detail || 'Failed', statusCls: 'err-text' };
      case 'rejected':
        return { icon: 'slash-circle', cls: 'warn', name: t.file_name, status: t.detail || 'Declined', statusCls: '' };
      case 'cancelled':
        return { icon: 'minus-circle', cls: 'muted', name: t.file_name, status: t.detail || 'Cancelled', statusCls: '' };
      default:
        return { icon: 'file', cls: 'muted', name: t.file_name, status: t.state, statusCls: '' };
    }
  }

  function renderRecent() {
    const list = $('recentList');
    if (!list) return;
    S.lastRecentRender = Date.now();
    const items = terminalList();
    const clearBtn = $('btnClearHistory');
    if (clearBtn) clearBtn.hidden = items.length === 0;
    if (!items.length) {
      list.replaceChildren(el('div', { class: 'recent-empty' },
        icon('clock'),
        el('div', {}, el('b', { text: 'No transfers yet' })),
        el('div', { text: 'Files you send and receive appear here — even after you restart DragZone.' }),
      ));
      return;
    }
    const rows = items.slice(0, 60).map((t) => {
      const d = terminalDisplay(t);
      const dirLabel = t.direction === 'send' ? `→ ${t.peer_name}` : `← ${t.peer_name}`;
      const sub = el('div', { class: 'rr-sub' },
        el('span', { text: `${dirLabel} · ${formatBytes(t.size)} · ${formatWhen(t.completed_at || t.updated_at)}` }),
        el('span', { class: d.statusCls, text: '· ' + d.status, title: d.status }),
      );
      const actions = [];
      if (t.state === 'done' && t.direction === 'receive' && t.saved_path) {
        actions.push(el('button', {
          class: 'btn ghost tiny', type: 'button', title: 'Show in folder',
          onclick: (ev) => { ev.stopPropagation(); showInFolder(t.saved_path); },
        }, icon('folder'), 'Show'));
      }
      if (t.direction === 'send' && (t.state === 'failed' || t.state === 'rejected' || t.state === 'cancelled')) {
        actions.push(el('button', {
          class: 'btn ghost tiny', type: 'button', title: 'Send this file again',
          onclick: (ev) => { ev.stopPropagation(); retryTransfer(t.id); },
        }, icon('refresh'), 'Retry'));
      }
      return el('div', { class: 'recent-row', dataset: { id: t.id } },
        el('div', { class: `rr-status ${d.cls}` }, icon(d.icon)),
        el('div', { class: 'rr-main' },
          el('div', { class: 'rr-name', text: d.name, title: d.name }),
          sub,
        ),
        actions.length ? el('div', { class: 'rr-actions' }, actions) : null,
      );
    });
    list.replaceChildren(...rows);
  }

  async function cancelTransfer(id) {
    const a = api();
    if (!a) return;
    try { await a.CancelTransfer(id); } catch (e) { toast('error', 'Couldn\'t cancel the transfer', errText(e)); }
  }

  async function retryTransfer(id) {
    const a = api();
    if (!a) return;
    try { await a.RetryTransfer(id); } catch (e) { toast('error', 'Couldn\'t retry the transfer', errText(e)); }
  }

  async function showInFolder(path) {
    const a = api();
    if (!a) return;
    try { await a.ShowInFolder(path); } catch (e) { toast('error', 'Couldn\'t open the folder', errText(e)); }
  }

  function handleTransferToasts(prev, t) {
    if (!prev || prev.state === t.state) return;
    const received = t.direction === 'receive';
    const from = received ? 'from' : 'to';
    if (t.state === 'done') {
      if (received) {
        const saved = t.saved_name || t.file_name;
        toast('success', `Received ${saved}`,
          `From ${t.peer_name} · saved to ${prettyFolder(t.saved_path)}`,
          { action: t.saved_path ? { label: 'Show in folder', onClick: () => showInFolder(t.saved_path) } : null, duration: 6500 });
      } else {
        let msg = `${t.file_name} · SHA-256 verified`;
        if (t.saved_name && t.saved_name !== t.file_name) msg += ` · saved as ${t.saved_name}`;
        toast('success', `Delivered to ${t.peer_name}`, msg);
      }
      return;
    }
    if (received) {
      if (t.state === 'failed') {
        toast('error', `Couldn't receive ${t.file_name}`, t.detail || 'The transfer failed.', { duration: 8000 });
      } else if (t.state === 'cancelled') {
        if (t.error_code === 'cancelled' || t.error_code === 'cancelled_by_sender') return; // own action / sender side shows nothing here? sender cancel shows toast on sender
        toast('info', `Transfer cancelled`, `${t.file_name} · ${t.detail || ''}`.trim());
      } else if (t.state === 'rejected') {
        if (t.error_code === 'timeout') toast('info', 'Request expired', `${t.file_name} from ${t.peer_name} · no response in time.`);
        else if (t.error_code === 'sender_disconnected' || t.error_code === 'cancelled' || t.error_code === 'cancelled_by_sender') toast('info', 'Request withdrawn', `${t.file_name} from ${t.peer_name}`);
      }
      return;
    }
    // outgoing
    if (t.state === 'rejected') {
      toast('warn', 'Transfer not accepted', `${t.file_name} · ${t.detail || 'Declined'}`);
    } else if (t.state === 'cancelled') {
      if (t.error_code === 'cancelled_by_peer') toast('info', 'Cancelled by ' + t.peer_name, `${t.file_name} · ${t.detail || ''}`.trim());
    } else if (t.state === 'interrupted') {
      toast('info', 'Connection interrupted', `${t.file_name} — ${t.detail || 'reconnecting…'}`, { duration: 3200 });
    } else if (t.state === 'failed') {
      toast('error', `Couldn't send ${t.file_name}`, t.detail || 'The transfer failed.', {
        duration: 8500,
        action: { label: 'Retry', onClick: () => retryTransfer(t.id) },
      });
    }
  }

  function applyTransfer(t) {
    const prev = S.transfers.get(t.id);
    if (!prev) S.order.unshift(t.id);
    S.transfers.set(t.id, t);
    const wasActive = isActive(prev);
    const nowActive = isActive(t);
    handleTransferToasts(prev, t);
    renderActive();
    if (!nowActive || (prev && !wasActive)) renderRecent();
    else if (prev && prev.state !== t.state && TERMINAL.has(t.state)) renderRecent();
  }

  // ---------------------------------------------------------------------------
  // Header / device / sidebar events
  // ---------------------------------------------------------------------------
  function hydrate(st) {
    S.device = st.device;
    S.status = st.status;
    S.config = st.config;
    S.trusted = st.trusted || [];
    S.peers = st.peers || [];
    S.offers = new Map((st.offers || []).map((o) => [o.transfer_id, o]));
    S.prompts = new Map((st.pair_prompts || []).map((p) => [p.session_id, p]));
    S.transfers = new Map();
    S.order = [];
    for (const t of (st.transfers || [])) {
      S.transfers.set(t.id, t);
      S.order.push(t.id);
    }
    ensureSelection();
  }

  function renderAll() {
    renderHeader();
    renderDeviceCard();
    renderPeers();
    renderDropzone();
    renderUpdatePill();
    renderActive();
    renderRecent();
    renderPrompt();
    if (S.modal === 'troubleshoot') updateDiagLive();
  }

  // ---------------------------------------------------------------------------
  // In-app updates (GitHub Releases feed, one-click install)
  // ---------------------------------------------------------------------------
  function openReleasePage(url) {
    if (!url) return;
    const a = api(); if (!a) return;
    a.OpenReleasePage(url).catch((e) => toast('error', 'Couldn’t open the release page', errText(e)));
  }

  function platformSummary() {
    const i = S.info || {};
    const p = i.platform || '';
    const a = i.arch || '';
    if (p === 'macos') {
      const chip = a === 'arm64' ? 'Apple Silicon (arm64)' : a === 'amd64' ? 'Intel (x86_64)' : a;
      return `macOS · ${chip}${i.universal ? ' · Universal' : ''}`;
    }
    if (p === 'windows') return `Windows · ${a === 'amd64' ? 'x64' : a === 'arm64' ? 'ARM64' : a}`;
    if (p === 'linux') return `Linux · ${a}`;
    return `${p} · ${a}`;
  }

  function logoSvg() {
    const svg = document.createElementNS(SVG_NS, 'svg');
    svg.setAttribute('aria-hidden', 'true');
    const use = document.createElementNS(SVG_NS, 'use');
    use.setAttribute('href', '#i-logo');
    svg.appendChild(use);
    return svg;
  }

  function assetPlatformLabel(name) {
    const n = String(name || '');
    if (n.includes('macos-universal')) return 'macOS · Universal (Apple Silicon + Intel)';
    if (n.includes('macos-arm64')) return 'macOS · Apple Silicon';
    if (n.includes('macos-amd64')) return 'macOS · Intel';
    if (n.includes('windows-amd64')) return 'Windows · x64';
    return '';
  }

  function updatePhaseInfo() {
    const u = S.update;
    const phase = u.progress ? u.progress.phase : (u.installMsg || null);
    if (u.error) return { phase: 'error', text: u.error, pct: null, indet: false };
    switch (phase) {
      case 'starting': return { phase, text: 'Starting download…', pct: null, indet: true };
      case 'downloading': {
        const p = u.progress || {};
        const pct = p.percent != null ? p.percent : 0;
        const text = p.total ? `Downloading… ${formatBytes(p.received || 0)} of ${formatBytes(p.total)} (${pct}%)` : `Downloading… ${formatBytes(p.received || 0)}`;
        return { phase, text, pct, indet: false };
      }
      case 'verifying': return { phase, text: 'Verifying the update (SHA-256)…', pct: null, indet: true };
      case 'extracting': return { phase, text: 'Preparing the update…', pct: null, indet: true };
      case 'installing': return { phase, text: 'Installing update…', pct: null, indet: true };
      case 'restarting': return { phase, text: 'Restarting DragZone — it will reopen in a moment…', pct: null, indet: true };
      default: return { phase: null, text: '', pct: null, indet: false };
    }
  }

  // Subtle pill in the title bar: "Update v0.2.1" (or "Updating… 42%").
  function renderUpdatePill() {
    const pill = $('updatePill');
    if (!pill) return;
    const u = S.update;
    const info = u.info;
    if (!info || !info.available) { pill.hidden = true; return; }
    pill.hidden = false;
    const busy = u.busy || !!u.progress || !!u.installMsg;
    const cur = (S.info && S.info.version) || info.current_version || '';
    let label = `Update v${info.latest_version}`;
    if (busy) {
      const ph = updatePhaseInfo();
      label = ph.phase === 'downloading' && ph.pct != null ? `Updating… ${ph.pct}%` : 'Updating…';
    }
    $('updatePillText').textContent = label;
    pill.classList.toggle('busy', busy);
    const tip = busy ? 'Installing update — click to see progress' : `Update available: v${info.latest_version} (installed: v${cur})`;
    pill.title = tip;
    pill.setAttribute('aria-label', tip);
  }

  async function installUpdate() {
    const a = api();
    if (!a || S.update.busy) return;
    S.update.busy = true;
    S.update.error = null;
    S.update.installMsg = 'starting';
    S.update.progress = null;
    renderUpdatePill(); refreshUpdateModal(); refreshUpdateSettingsUI();
    try {
      await a.InstallUpdate();
      S.update.installMsg = 'restarting';
    } catch (e) {
      S.update.busy = false;
      S.update.installMsg = null;
      S.update.progress = null;
      S.update.error = errText(e);
      toast('error', 'Update failed', errText(e), { duration: 9000 });
    }
    renderUpdatePill(); refreshUpdateModal(); refreshUpdateSettingsUI();
  }

  function buildUpdateModal() {
    const info = S.update.info || {};
    const cur = (S.info && S.info.version) || info.current_version || '';
    const notesText = info.notes && info.notes.trim() ? info.notes.trim() : 'No release notes were provided for this release.';
    let meta = '';
    if (info.published_at) {
      const d = new Date(info.published_at);
      if (!isNaN(d.getTime())) meta += 'Released ' + d.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' }) + ' · ';
    }
    if (info.asset_size) meta += formatBytes(info.asset_size) + ' · ';
    meta += assetPlatformLabel(info.asset_name) || platformSummary();
    const statusBox = el('div', { id: 'updStatusBox' });
    const progressBox = el('div', { class: 'update-progress-box', id: 'updProgressBox', hidden: true });
    const foot = el('div', { class: 'modal-foot', id: 'updFoot' });
    S.updateModalRefs = { statusBox, progressBox, foot };
    const modal = el('div', { class: 'modal update', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': 'updateTitle' },
      el('div', { class: 'modal-head' },
        el('div', { class: 'update-head-icon' }, icon('download')),
        el('div', { class: 'modal-head-text' },
          el('h2', { class: 'modal-title', id: 'updateTitle', text: 'Software update' }),
          el('div', { class: 'modal-desc', text: `A newer version of DragZone is available — you have v${cur}.` }),
        ),
        modalCloseButton(),
      ),
      el('div', { class: 'modal-body' },
        el('div', { class: 'uv-box' },
          el('div', { class: 'uv-row' },
            el('div', { class: 'uv-col' },
              el('div', { class: 'uv-label', text: 'Installed' }),
              el('div', { class: 'uv-ver', text: 'v' + cur }),
            ),
            el('div', { class: 'uv-arrow' }, icon('arrow-right')),
            el('div', { class: 'uv-col right' },
              el('div', { class: 'uv-label', text: 'Available' }),
              el('div', { class: 'uv-ver new', text: 'v' + (info.latest_version || '') }),
            ),
          ),
          el('div', { class: 'uv-meta', text: meta }),
        ),
        el('div', { class: 'notes-card' },
          el('div', { class: 'notes-head', text: `What’s new in v${info.latest_version || ''}` }),
          el('pre', { class: 'release-notes', text: notesText }),
        ),
        statusBox,
        progressBox,
      ),
      foot,
    );
    refreshUpdateModal();
    return modal;
  }

  function refreshUpdateModal() {
    if (S.modal !== 'update' || !S.modalEl || !S.updateModalRefs) return;
    const refs = S.updateModalRefs;
    if (!refs.statusBox.isConnected) { S.updateModalRefs = null; return; }
    const u = S.update;
    const info = u.info || {};
    const busy = u.busy || !!u.progress || !!u.installMsg;
    const ph = updatePhaseInfo();

    refs.statusBox.replaceChildren();
    if (u.error) {
      refs.statusBox.appendChild(el('div', { class: 'form-error', text: 'Update failed: ' + u.error }));
    } else if (!busy) {
      if (info.can_install) {
        refs.statusBox.appendChild(el('div', { class: 'setting-help', text: 'The update is downloaded from GitHub Releases, verified against the release’s SHA-256 checksums and installed automatically. DragZone restarts itself when it finishes.' }));
      } else {
        refs.statusBox.appendChild(el('div', { class: 'update-note-warn', text: info.reason || 'Automatic installation is not available for this copy. Download the new version from the release page.' }));
      }
    }
    refs.statusBox.hidden = !refs.statusBox.hasChildNodes();

    refs.progressBox.replaceChildren();
    if (busy && !u.error) {
      refs.progressBox.hidden = false;
      const fill = el('div', { class: 'up-fill' + (ph.indet ? ' indeterminate' : '') });
      if (!ph.indet && ph.pct != null) fill.style.width = ph.pct + '%';
      refs.progressBox.append(
        el('div', { class: 'upd-status-line', text: ph.text }),
        el('div', { class: 'up-track', role: 'progressbar', 'aria-label': 'Update progress', 'aria-valuemin': '0', 'aria-valuemax': '100', 'aria-valuenow': ph.pct != null ? String(ph.pct) : '' }, fill),
      );
    } else {
      refs.progressBox.hidden = true;
    }

    refs.foot.replaceChildren();
    if (busy && !u.error) {
      refs.foot.appendChild(el('button', { class: 'btn secondary', type: 'button', onclick: () => setModal(null) }, 'Hide'));
      return;
    }
    refs.foot.appendChild(el('button', { class: 'btn ghost', type: 'button', onclick: () => setModal(null) }, 'Later'));
    if (info.html_url) refs.foot.appendChild(el('button', { class: 'btn secondary', type: 'button', onclick: () => openReleasePage(info.html_url) }, 'Release notes'));
    if (info.can_install) {
      refs.foot.appendChild(el('button', { class: 'btn primary', type: 'button', onclick: () => installUpdate() }, icon('download'), u.error ? 'Try again' : 'Update now'));
    } else if (info.html_url) {
      refs.foot.appendChild(el('button', { class: 'btn primary', type: 'button', onclick: () => openReleasePage(info.html_url) }, icon('download'), 'Download'));
    }
  }

  function updateSettingsStatusText() {
    const node = $('updStatus');
    if (!node) return;
    const u = S.update;
    const info = u.info;
    const ver = (S.info && S.info.version) || (info && info.current_version) || '';
    node.className = 'upd-status';
    if (u.checking) { node.textContent = 'Checking GitHub Releases…'; return; }
    if (u.busy) { node.textContent = 'Installing update…'; return; }
    if (u.checkError) { node.className = 'upd-status bad'; node.textContent = 'Couldn’t check for updates: ' + u.checkError; return; }
    if (u.error) { node.className = 'upd-status bad'; node.textContent = 'Update failed: ' + u.error; return; }
    if (info && info.available) {
      node.replaceChildren('Version ', el('strong', { text: 'v' + ver }), ` · update v${info.latest_version} is available`);
      return;
    }
    if (info && info.up_to_date) {
      const latest = info.latest_version && info.latest_version !== ver ? ` (latest v${info.latest_version})` : '';
      node.className = 'upd-status ok';
      node.replaceChildren('Version ', el('strong', { text: 'v' + ver }), ` · up to date${latest}`);
      return;
    }
    node.replaceChildren('Version ', el('strong', { text: 'v' + ver }));
  }

  // "What's new in this version": bundled notes for the running version, or
  // the latest release notes when the running version is the latest release.
  function currentVersionNotes() {
    if (S.info && S.info.release_notes) return S.info.release_notes;
    const info = S.update.info;
    const cur = (S.info && S.info.version) || '';
    if (info && info.notes && info.latest_version === cur) return info.notes;
    return '';
  }

  function refreshAboutNotes() {
    const toggle = $('btnAboutNotes');
    const wrap = $('aboutNotes');
    if (!toggle || !wrap) return;
    const cur = (S.info && S.info.version) || '';
    const notes = currentVersionNotes();
    if (!notes) { toggle.hidden = true; wrap.hidden = true; return; }
    toggle.hidden = false;
    const open = !wrap.hidden;
    toggle.textContent = open ? `Hide what’s new in v${cur}` : `What’s new in v${cur}`;
    wrap.replaceChildren(
      el('div', { class: 'notes-head', text: `What’s new in DragZone v${cur}` }),
      el('pre', { class: 'release-notes', text: notes }),
    );
    wrap.hidden = !open;
  }

  function refreshUpdateSettingsUI() {
    const btn = $('btnCheckUpdate');
    if (btn) {
      btn.classList.toggle('busy', !!S.update.checking);
      btn.textContent = S.update.checking ? 'Checking…' : 'Check for updates';
    }
    updateSettingsStatusText();
    refreshAboutNotes();
  }

  async function manualUpdateCheck() {
    const a = api();
    if (!a || S.update.checking) return;
    S.update.checking = true;
    S.update.checkError = null;
    refreshUpdateSettingsUI();
    try {
      const info = await a.CheckForUpdate();
      S.update.info = info;
    } catch (e) {
      S.update.checkError = errText(e);
    }
    S.update.checking = false;
    refreshUpdateSettingsUI();
    renderUpdatePill();
    refreshUpdateModal();
  }

  // ---------------------------------------------------------------------------
  // Theme
  // ---------------------------------------------------------------------------
  const lightMq = window.matchMedia ? window.matchMedia('(prefers-color-scheme: light)') : null;

  function applyTheme() {
    const pref = (S.config && S.config.appearance) || 'system';
    let theme = pref;
    if (pref === 'system') theme = lightMq && lightMq.matches ? 'light' : 'dark';
    document.documentElement.dataset.theme = theme === 'light' ? 'light' : 'dark';
  }

  if (lightMq && lightMq.addEventListener) lightMq.addEventListener('change', applyTheme);

  // ---------------------------------------------------------------------------
  // Prompts: incoming offers & pairing
  // ---------------------------------------------------------------------------
  function nextPrompt() {
    const offers = [...S.offers.values()].sort((a, b) => new Date(a.expires_at) - new Date(b.expires_at));
    if (offers.length) {
      return { key: 'offer:' + offers[0].transfer_id, kind: 'offer', data: offers[0], more: offers.length - 1 };
    }
    const prompts = [...S.prompts.values()].sort((a, b) => String(a.session_id).localeCompare(String(b.session_id)));
    if (prompts.length) {
      return { key: 'pair:' + prompts[0].session_id, kind: 'pair', data: prompts[0], more: prompts.length - 1 };
    }
    return null;
  }

  function promptTrustHtml(trusted, shortId) {
    return trusted
      ? [el('span', { class: 'trust-pill trusted' }, icon('shield-check'), 'Verified device')]
      : [el('span', { class: 'trust-pill untrusted' }, icon('shield-alert'), 'Unverified device')];
  }

  function buildOfferModal(o, more) {
    const refs = {};
    const fi = fileInfo(o.file_name);
    const trusted = !!o.peer_trusted;
    const timerText = el('span', { text: '' });
    const timerWrap = el('div', { class: 'offer-timer' }, icon('clock'), timerText);
    refs.timerWrap = timerWrap;
    refs.timerText = timerText;
    refs.offerId = o.transfer_id;

    const acceptBtn = el('button', { class: 'btn primary', type: 'button' }, icon('check'), 'Accept file');
    const declineBtn = el('button', { class: 'btn secondary', type: 'button' }, 'Decline');
    acceptBtn.addEventListener('click', async () => {
      const a = api();
      if (!a) return;
      acceptBtn.classList.add('busy'); declineBtn.classList.add('busy');
      acceptBtn.lastChild.textContent = 'Accepting…';
      try {
        await a.RespondOffer(o.transfer_id, true);
      } catch (e) {
        acceptBtn.classList.remove('busy'); declineBtn.classList.remove('busy');
        acceptBtn.lastChild.textContent = 'Accept file';
        toast('error', 'Couldn\'t accept the file', errText(e));
      }
    });
    declineBtn.addEventListener('click', async () => {
      const a = api();
      if (!a) return;
      acceptBtn.classList.add('busy'); declineBtn.classList.add('busy');
      try {
        await a.RespondOffer(o.transfer_id, false);
      } catch (e) {
        acceptBtn.classList.remove('busy'); declineBtn.classList.remove('busy');
        toast('error', 'Couldn\'t decline the request', errText(e));
      }
    });

    const facts = [
      el('div', { class: 'fact' }, icon('folder'),
        el('div', { class: 'fact-text' }, 'Saves to ', el('b', { class: 'mono', text: o.saved_to || 'Documents/DragZone', title: o.saved_to || '' }))),
    ];
    if (o.resuming && o.resume_from > 0) {
      facts.push(el('div', { class: 'fact' }, icon('refresh'),
        el('div', { class: 'fact-text' }, 'Resumes an interrupted transfer at ', el('b', { text: formatBytes(o.resume_from) }), ' of ', el('b', { text: formatBytes(o.size) }), '.')));
    }

    const safety = trusted
      ? el('div', { class: 'safety-note' }, icon('shield-check'),
        el('div', {}, el('b', { text: 'DragZone won’t open or run this file. ' }), 'It is saved to your download folder only after its integrity is verified.'))
      : el('div', { class: 'safety-note warn' }, icon('shield-alert'),
        el('div', {}, el('b', { text: 'Unverified device. ' }), `Its identity hasn’t been confirmed yet (fingerprint ${o.peer_short_id}). Only accept this file if you know who sent it.`));

    const modal = el('div', { class: 'modal offer', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': 'offerTitle' },
      el('div', { class: 'modal-head' },
        el('div', { class: 'modal-head-text' },
          el('h2', { class: 'modal-title', id: 'offerTitle', text: 'Incoming file' }),
        ),
      ),
      el('div', { class: 'modal-body', style: { paddingTop: '2px' } },
        el('div', { class: 'offer-sender' },
          avatar(o.peer_platform, ''),
          el('div', { class: 'offer-sender-text' },
            el('div', { class: 'offer-sender-name', text: o.peer_name }),
            el('div', { class: 'offer-sender-meta', text: `${platformLabel(o.peer_platform)} · Fingerprint ${o.peer_short_id}` }),
          ),
          promptTrustHtml(trusted, o.peer_short_id),
        ),
        el('div', { class: 'offer-file' },
          fileTile(o.file_name),
          el('div', { class: 'offer-file-text' },
            el('div', { class: 'of-name', text: o.file_name, title: o.file_name }),
            el('div', { class: 'of-meta', text: `${formatBytes(o.size)} · ${fi.label}${o.safe_name && o.safe_name !== o.file_name ? ` · saved as ${o.safe_name}` : ''}` }),
          ),
        ),
        el('div', { class: 'offer-facts' }, facts),
        safety,
      ),
      el('div', { class: 'offer-foot' },
        timerWrap,
        declineBtn,
        acceptBtn,
      ),
    );
    if (more > 0) modal.appendChild(el('div', { class: 'more-offers', text: `${more} more request${more > 1 ? 's' : ''} waiting` }));
    refs.modal = modal;
    refs.offer = o;
    updateOfferCountdown(refs);
    return refs;
  }

  function updateOfferCountdown(refs) {
    if (!refs || !refs.timerText) return;
    const o = refs.offer;
    const ms = new Date(o.expires_at).getTime() - Date.now();
    refs.timerText.textContent = ms > 0 ? `Expires in ${formatCountdown(ms)}` : 'Expiring…';
    refs.timerWrap.classList.toggle('urgent', ms < 15000);
  }

  function buildPairModal(p, more) {
    const refs = { session_id: p.session_id };
    const cancelBtn = el('button', { class: 'btn secondary', type: 'button' }, 'Cancel');
    const okBtn = el('button', { class: 'btn primary', type: 'button' }, icon('shield-check'), 'Codes match — Trust');
    cancelBtn.addEventListener('click', async () => {
      const a = api(); if (!a) return;
      cancelBtn.classList.add('busy'); okBtn.classList.add('busy');
      try { await a.RespondPair(p.session_id, false); }
      catch (e) { cancelBtn.classList.remove('busy'); okBtn.classList.remove('busy'); toast('error', 'Pairing', errText(e)); }
    });
    okBtn.addEventListener('click', async () => {
      const a = api(); if (!a) return;
      cancelBtn.classList.add('busy'); okBtn.classList.add('busy');
      try { await a.RespondPair(p.session_id, true); }
      catch (e) { cancelBtn.classList.remove('busy'); okBtn.classList.remove('busy'); toast('error', 'Pairing', errText(e)); }
    });
    const modal = el('div', { class: 'modal pair', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': 'pairTitle' },
      el('div', { class: 'modal-head' },
        el('div', { class: 'modal-head-text' },
          el('h2', { class: 'modal-title', id: 'pairTitle', text: 'Verify this device' }),
          el('div', { class: 'modal-desc', text: `Compare this code with the one shown on ${p.peer_name}. Only continue if both codes are identical.` }),
        ),
      ),
      el('div', { class: 'pair-body' },
        el('div', { class: 'pair-peer' },
          avatar(p.peer_platform, ''),
          el('span', {}, 'Pairing with ', el('b', { text: p.peer_name })),
        ),
        el('div', { class: 'pair-code', text: p.code, 'aria-label': `Pairing code ${p.code}` }),
        el('p', { class: 'pair-note' }, el('b', { text: 'If the codes don’t match, cancel. ' }), 'A different code can mean someone is impersonating the device.'),
        el('div', { class: 'pair-fp', text: `${platformLabel(p.peer_platform)} · Fingerprint ${p.peer_short_id}` }),
      ),
      el('div', { class: 'pair-foot' }, cancelBtn, okBtn),
    );
    if (more > 0) modal.appendChild(el('div', { class: 'more-offers', style: { paddingBottom: '12px' }, text: `${more} more verification request${more > 1 ? 's' : ''} waiting` }));
    refs.modal = modal;
    return refs;
  }

  function renderPrompt() {
    const root = $('promptRoot');
    if (!root) return;
    if (S.fatal) { root.hidden = true; return; }
    const next = nextPrompt();
    if (!next) {
      S.promptKey = null; S.promptData = null; S.promptRefs = null;
      root.hidden = true;
      root.replaceChildren();
      return;
    }
    root.hidden = false;
    if (next.key === S.promptKey && S.promptRefs) {
      // Same prompt still open: only refresh dynamic bits (countdown).
      if (next.kind === 'offer') {
        S.promptRefs.offer = next.data;
        updateOfferCountdown(S.promptRefs);
      }
      return;
    }
    S.promptKey = next.key;
    S.promptData = next.data;
    S.promptRefs = next.kind === 'offer' ? buildOfferModal(next.data, next.more) : buildPairModal(next.data, next.more);
    root.replaceChildren(S.promptRefs.modal);
  }

  // ---------------------------------------------------------------------------
  // Settings / Troubleshooting modal
  // ---------------------------------------------------------------------------
  function setModal(kind) {
    S.modal = kind;
    const root = $('modalRoot');
    S.updateModalRefs = null;
    if (!kind) {
      S.modalEl = null;
      root.hidden = true;
      root.replaceChildren();
      root.onclick = null;
      document.removeEventListener('keydown', onModalKeydown);
      return;
    }
    S.modalEl = kind === 'settings' ? buildSettingsModal() : kind === 'update' ? buildUpdateModal() : buildTroubleshootModal();
    root.hidden = false;
    root.replaceChildren(S.modalEl);
    if (kind === 'update') refreshUpdateModal();
    if (kind === 'settings') refreshUpdateSettingsUI();
    root.onclick = (ev) => { if (ev.target === root) setModal(null); };
    document.addEventListener('keydown', onModalKeydown);
  }

  function onModalKeydown(ev) {
    if (ev.key === 'Escape' && S.modal) { ev.preventDefault(); setModal(null); }
  }

  function modalCloseButton() {
    return el('button', { class: 'icon-btn small modal-close', type: 'button', 'aria-label': 'Close', title: 'Close', onclick: () => setModal(null) }, icon('x'));
  }

  function buildSettingsModal() {
    const cfg = S.config;
    const nameInput = el('input', { class: 'input', id: 'setName', type: 'text', maxlength: '48', autocomplete: 'off', spellcheck: 'false', value: cfg.device_name, placeholder: 'Device name' });
    const dlEl = el('div', { class: 'path-text', title: cfg.download_dir }, el('bdi', { text: cfg.download_dir }));
    dlEl.dataset.value = cfg.download_dir;
    const pickBtn = el('button', { class: 'btn secondary small', type: 'button' }, 'Change…');
    pickBtn.addEventListener('click', async () => {
      const a = api(); if (!a) return;
      try {
        const dir = await a.PickDownloadDir();
        if (dir) {
          dlEl.dataset.value = dir;
          dlEl.title = dir;
          dlEl.replaceChildren(el('bdi', { text: dir }));
        }
      } catch (e) { showSettingsError(errText(e)); }
    });
    const autoInput = el('input', { type: 'checkbox', id: 'setAuto' });
    autoInput.checked = !!cfg.auto_accept_trusted;
    const autoUpdateInput = el('input', { type: 'checkbox', id: 'setAutoUpdate' });
    autoUpdateInput.checked = cfg.check_for_updates !== false;
    const checkUpdateBtn = el('button', { class: 'btn secondary small', id: 'btnCheckUpdate', type: 'button' }, 'Check for updates');
    checkUpdateBtn.addEventListener('click', () => manualUpdateCheck());
    const aboutNotesToggle = el('button', { class: 'link-btn about-notes-toggle', id: 'btnAboutNotes', type: 'button', hidden: true }, 'What’s new');
    const aboutNotesWrap = el('div', { class: 'notes-card about-notes', id: 'aboutNotes', hidden: true });
    aboutNotesToggle.addEventListener('click', () => {
      aboutNotesWrap.hidden = !aboutNotesWrap.hidden;
      refreshAboutNotes();
    });
    const seg = el('div', { class: 'segmented', role: 'radiogroup', 'aria-label': 'Appearance' });
    let appearance = cfg.appearance || 'system';
    const opts = [['system', 'System'], ['light', 'Light'], ['dark', 'Dark']];
    const segButtons = opts.map(([val, label]) => {
      const b = el('button', { type: 'button', role: 'radio', 'aria-checked': val === appearance ? 'true' : 'false', class: val === appearance ? 'active' : '', text: label });
      b.addEventListener('click', () => {
        appearance = val;
        for (const sb of segButtons) { const on = sb.dataset.value === val; sb.classList.toggle('active', on); sb.setAttribute('aria-checked', on ? 'true' : 'false'); }
      });
      b.dataset.value = val;
      return b;
    });
    seg.append(...segButtons);
    const errEl = el('div', { class: 'form-error', id: 'setError', role: 'alert', hidden: true });
    const trustedWrap = el('div', { class: 'trusted-list' });
    const fillTrusted = () => {
      if (!S.trusted.length) {
        trustedWrap.replaceChildren(el('div', { class: 'trusted-empty', text: 'No verified devices yet. Use “Verify” next to a nearby device to confirm its identity.' }));
        return;
      }
      trustedWrap.replaceChildren(...S.trusted.map((tp) => el('div', { class: 'trusted-row' },
        icon('shield-check'),
        el('div', { class: 'trusted-text' },
          el('div', { class: 'trusted-name', text: tp.name }),
          el('div', { class: 'trusted-fp mono', text: shortFp(tp.device_id) }),
        ),
        el('button', {
          class: 'btn ghost tiny', type: 'button', title: `Remove ${tp.name} from verified devices`,
          onclick: async () => {
            const a = api(); if (!a) return;
            try { await a.UntrustPeer(tp.device_id); toast('info', 'Device removed from verified list', tp.name + ' will need to be verified again.'); }
            catch (e) { toast('error', 'Couldn\'t update verified devices', errText(e)); }
          },
        }, 'Forget'),
      )));
    };
    fillTrusted();
    S.modalRefs = { fillTrusted };
    refreshUpdateSettingsUI();

    let saving = false;
    const showErr = (msg) => { errEl.textContent = msg; errEl.hidden = false; };
    const saveBtn = el('button', { class: 'btn primary', type: 'button' }, 'Save changes');
    const cancelBtn = el('button', { class: 'btn secondary', type: 'button', onclick: () => setModal(null) }, 'Cancel');
    const doSave = async () => {
      const a = api(); if (!a || saving) return;
      errEl.hidden = true;
      const patch = {};
      const name = nameInput.value.trim();
      if (name !== cfg.device_name) patch.device_name = name;
      const dl = dlEl.dataset.value;
      if (dl !== cfg.download_dir) patch.download_dir = dl;
      if (autoInput.checked !== !!cfg.auto_accept_trusted) patch.auto_accept_trusted = autoInput.checked;
      if (appearance !== (cfg.appearance || 'system')) patch.appearance = appearance;
      if (autoUpdateInput.checked !== (cfg.check_for_updates !== false)) patch.check_for_updates = autoUpdateInput.checked;
      if (!Object.keys(patch).length) { setModal(null); return; }
      saving = true;
      saveBtn.classList.add('busy'); saveBtn.textContent = 'Saving…';
      try {
        await a.UpdateSettings(patch);
        saving = false;
        setModal(null);
        toast('success', 'Settings saved');
      } catch (e) {
        saving = false;
        saveBtn.classList.remove('busy'); saveBtn.textContent = 'Save changes';
        showErr(errText(e));
      }
    };
    saveBtn.addEventListener('click', doSave);
    nameInput.addEventListener('keydown', (ev) => { if (ev.key === 'Enter') { ev.preventDefault(); doSave(); } });

    return el('div', { class: 'modal', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': 'settingsTitle' },
      el('div', { class: 'modal-head' },
        el('div', { class: 'modal-head-text' },
          el('h2', { class: 'modal-title', id: 'settingsTitle', text: 'Settings' }),
          el('div', { class: 'modal-desc', text: 'Preferences are stored on this device only.' }),
        ),
        modalCloseButton(),
      ),
      el('div', { class: 'modal-body' },
        el('div', { class: 'setting-group' },
          el('label', { class: 'setting-label', for: 'setName', text: 'Device name' }),
          nameInput,
          el('div', { class: 'setting-help', text: 'Shown to other devices on your network.' }),
        ),
        el('div', { class: 'setting-group' },
          el('div', { class: 'setting-label', text: 'Save received files to' }),
          el('div', { class: 'path-row' }, dlEl, pickBtn),
          el('div', { class: 'setting-help', text: 'Incoming files are verified here first; existing files are never overwritten.' }),
        ),
        el('label', { class: 'switch' },
          autoInput,
          el('span', { class: 'switch-track' }),
          el('span', { class: 'switch-text' },
            el('span', { class: 'switch-title', text: 'Auto-accept from verified devices' }),
            el('span', { class: 'switch-desc', text: 'Skip the accept prompt for devices you’ve verified. Unverified devices always ask first.' }),
          ),
        ),
        el('div', { class: 'setting-group' },
          el('div', { class: 'setting-label', text: 'Appearance' }),
          seg,
        ),
        el('div', { class: 'setting-group' },
          el('div', { class: 'setting-label', text: 'About & updates' }),
          el('div', { class: 'about-card' },
            el('div', { class: 'about-logo' }, logoSvg()),
            el('div', { class: 'about-text', title: (S.info && S.info.config_dir) ? `Data folder: ${S.info.config_dir}` : '' },
              el('div', { class: 'about-title' },
                el('span', { class: 'about-name', text: 'DragZone' }),
                el('span', { class: 'about-ver', text: 'v' + ((S.info && S.info.version) || '') }),
              ),
              el('div', { class: 'about-sub', text: `Protocol DZP/${(S.info && S.info.protocol) || 1} · ${platformSummary()}` }),
            ),
          ),
          aboutNotesToggle,
          aboutNotesWrap,
          el('div', { class: 'update-settings-row' },
            el('div', { class: 'upd-status', id: 'updStatus' }, 'Version ', el('strong', { text: 'v' + ((S.info && S.info.version) || '') })),
            checkUpdateBtn,
          ),
          el('label', { class: 'switch' },
            autoUpdateInput,
            el('span', { class: 'switch-track' }),
            el('span', { class: 'switch-text' },
              el('span', { class: 'switch-title', text: 'Check for updates automatically' }),
              el('span', { class: 'switch-desc', text: 'Asks GitHub Releases at startup and offers one-click updates verified by SHA-256. No personal data is sent.' }),
            ),
          ),
        ),
        el('div', { class: 'setting-group' },
          el('div', { class: 'setting-label', text: 'Verified devices' }),
          trustedWrap,
          el('div', { class: 'setting-help', text: 'Verification is remembered by each device’s cryptographic identity on this device.' }),
        ),
        errEl,
      ),
      el('div', { class: 'modal-foot' }, cancelBtn, saveBtn),
    );
  }

  function diagData() {
    const st = S.status || {};
    const d = st.discovery || {};
    return { st, d };
  }

  function buildDiagLive() {
    const { st, d } = diagData();
    const wrap = el('div', { id: 'diagLive' });
    const addrs = st.addresses || [];
    const addrRows = addrs.map((a, i) => el('button', {
      class: 'addr-row', type: 'button', title: 'Copy address',
      onclick: () => copyText(a, 'Address copied', a),
    }, el('span', { class: 'mono', text: a }), i === 0 ? el('span', { class: 'addr-label', text: 'primary' }) : null, icon('copy')));

    const mdnsOk = !!d.mdns_enabled && !!d.mdns_advertised && !!d.mdns_browsing;
    const mdnsOn = !!d.mdns_enabled;
    const mdnsText = !mdnsOn ? 'Disabled' : mdnsOk ? 'Advertising & browsing' : (d.mdns_error ? 'Unavailable' : (d.mdns_advertised ? 'Advertising…' : 'Starting…'));
    const udpOk = !!d.udp_enabled && !!d.udp_listening;
    const udpOn = !!d.udp_enabled;
    const udpText = !udpOn ? 'Disabled' : udpOk ? `Listening on UDP ${d.discovery_port || ''}`.trim() : 'Unavailable';

    wrap.append(
      el('div', { class: 'diag-grid' },
        el('div', { class: 'diag-card' },
          el('div', { class: 'diag-title', text: 'This device' }),
          el('dl', { style: { margin: '0' } },
            el('div', { class: 'kv' }, el('dt', { text: 'Status' }), el('dd', { class: st.listening ? 'ok' : 'bad', text: st.listening ? 'Listening for transfers' : 'Not listening' })),
            st.port_fallback
              ? el('div', { class: 'kv' }, el('dt', { text: 'Port' }), el('dd', { text: `TCP ${st.port} (${st.requested_port} was busy)` }))
              : el('div', { class: 'kv' }, el('dt', { text: 'Port' }), el('dd', { text: `TCP ${st.port || '—'}` })),
            el('div', { class: 'kv' }, el('dt', { text: 'mDNS / Bonjour' }), el('dd', { class: mdnsOk ? 'ok' : (mdnsOn ? 'bad' : ''), text: mdnsText, title: d.mdns_error || '' })),
            el('div', { class: 'kv' }, el('dt', { text: 'UDP broadcast' }), el('dd', { class: udpOk ? 'ok' : (udpOn ? 'bad' : ''), text: udpText, title: d.udp_error || '' })),
            el('div', { class: 'kv' }, el('dt', { text: 'Version' }), el('dd', { text: S.info ? `${S.info.version} · ${S.info.platform}/${S.info.arch}` : '—' })),
            el('div', { class: 'kv' }, el('dt', { text: 'Fingerprint' }), el('dd', { class: 'mono', text: S.device ? S.device.short_id : '—' })),
          ),
          (d.mdns_error || d.udp_error) ? el('div', { class: 'form-error', style: { marginTop: '8px' }, text: d.udp_error || d.mdns_error }) : null,
        ),
        el('div', { class: 'diag-card' },
          el('div', { class: 'diag-title', text: 'Addresses for other devices' }),
          addrs.length ? el('div', { class: 'addr-list' }, addrRows) : el('div', { class: 'setting-help', text: 'No network addresses found.' }),
          el('div', { class: 'setting-help', style: { marginTop: '8px' }, text: 'On the other computer, enter one of these under “Connect by address”, or let it find this device automatically.' }),
        ),
      ),
    );
    return wrap;
  }

  function updateDiagLive() {
    if (S.modal !== 'troubleshoot' || !S.modalEl) return;
    const old = S.modalEl.querySelector('#diagLive');
    if (old) old.replaceWith(buildDiagLive());
  }

  function buildDiagnosticsText() {
    const st = S.status || {};
    const d = st.discovery || {};
    const lines = [
      'DragZone diagnostics',
      `Version: ${S.info ? S.info.version : '?'} (protocol ${S.info ? S.info.protocol : '?'})`,
      `Platform: ${S.info ? `${S.info.platform}/${S.info.arch}` : '?'}`,
      `Device: "${S.config ? S.config.device_name : ''}" · fingerprint ${S.device ? S.device.short_id : '?'} · id ${S.device ? S.device.id : '?'}`,
      `Listening: ${st.listening ? 'yes' : 'no'} · port ${st.port} (requested ${st.requested_port}, fallback ${st.port_fallback ? 'yes' : 'no'})`,
      `Addresses: ${(st.addresses || []).join(', ') || 'none'}`,
      `mDNS: enabled=${d.mdns_enabled} advertised=${d.mdns_advertised} browsing=${d.mdns_browsing}${d.mdns_error ? ' error=' + d.mdns_error : ''}`,
      `UDP discovery: enabled=${d.udp_enabled} listening=${d.udp_listening} port=${d.discovery_port || ''}${d.udp_error ? ' error=' + d.udp_error : ''}`,
      `Download folder: ${st.download_dir || ''}`,
      `Partial folder: ${st.partial_dir || ''}`,
      `Config folder: ${st.config_dir || ''}`,
      `History: ${terminalList().length} finished transfers (${(st.config_dir || '')}/history.json)`,
      `Updates: automatic check ${(S.config && S.config.check_for_updates !== false) ? 'on' : 'off'} · current v${S.info ? S.info.version : '?'}${S.update.info && S.update.info.latest_version ? ' · latest checked v' + S.update.info.latest_version : ''}`,
      'Peers:',
    ];
    if (!S.peers.length) lines.push('  (none discovered)');
    for (const p of S.peers) {
      lines.push(`  - ${p.name} [${p.platform}] state=${p.state} trusted=${p.trusted} address=${p.address || '-'} sources=${(p.sources || []).join('+')} fp=${p.short_id}${p.last_error ? ' error=' + p.last_error : ''}`);
    }
    return lines.join('\n');
  }

  function buildTroubleshootModal() {
    const addrInput = el('input', { class: 'input mono', id: 'tdAddr', type: 'text', inputmode: 'url', autocomplete: 'off', autocapitalize: 'off', spellcheck: 'false', placeholder: '192.168.1.23', 'aria-label': 'Other device address' });
    const errEl = el('div', { class: 'form-error', role: 'alert', hidden: true });
    const okEl = el('div', { class: 'form-ok', role: 'status', hidden: true });
    const btn = el('button', { class: 'btn primary small', type: 'submit' }, 'Connect');
    const form = el('form', { class: 'td-connect', novalidate: true },
      el('div', { class: 'connect-row' }, addrInput, btn),
      el('div', { class: 'setting-help', text: 'Enter the address shown under “This device” on the other computer (for example 192.168.18.7:47833).' }),
      errEl, okEl,
    );
    form.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const a = api(); if (!a) return;
      errEl.hidden = true; okEl.hidden = true;
      const raw = addrInput.value.trim();
      if (!raw) { errEl.textContent = 'Enter the other device’s address first.'; errEl.hidden = false; addrInput.focus(); return; }
      btn.classList.add('busy'); btn.textContent = 'Connecting…';
      try {
        const peer = await a.ConnectByAddress(raw);
        btn.classList.remove('busy'); btn.textContent = 'Connect';
        okEl.textContent = `Connected to ${peer.name} (${platformLabel(peer.platform)}). It is now selected on the left — you can send files to it.`;
        okEl.hidden = false;
        addrInput.value = '';
        toast('success', `Connected to ${peer.name}`, 'It is selected in Nearby devices.');
      } catch (e) {
        btn.classList.remove('busy'); btn.textContent = 'Connect';
        errEl.textContent = errText(e);
        errEl.hidden = false;
      }
    });

    const copyDiagBtn = el('button', { class: 'btn secondary small', type: 'button' }, icon('copy'), 'Copy diagnostics');
    copyDiagBtn.addEventListener('click', async () => {
      const text = buildDiagnosticsText();
      const a = api();
      if (a) a.CopyText(text);
      copyDiagBtn.lastChild.textContent = 'Copied';
      toast('success', 'Diagnostics copied', 'Paste them into a message if you need help.', { duration: 2600 });
      setTimeout(() => { if (copyDiagBtn.isConnected) copyDiagBtn.lastChild.textContent = 'Copy diagnostics'; }, 2000);
    });

    const tips = [
      ['wifi', el('span', {}, el('b', { text: 'Same network: ' }), 'both computers must be on the same Wi‑Fi or Ethernet. Guest Wi‑Fi and “client isolation” block direct connections between devices.')],
      ['laptop', el('span', {}, el('b', { text: 'macOS: ' }), 'allow DragZone under System Settings → Privacy & Security → Local Network, and accept any firewall prompt.')],
      ['windows', el('span', {}, el('b', { text: 'Windows: ' }), 'when Windows Security asks, allow DragZone on Private networks. Public-network profiles and third-party firewalls often block discovery.')],
      ['lock', el('span', {}, el('b', { text: 'VPNs: ' }), 'disconnect the VPN or exclude your local network — VPN adapters can hide devices from each other.')],
      ['link', el('span', {}, el('b', { text: 'Manual connect: ' }), 'enter the other device’s address above. For it to send to you too, enter this device’s address on the other computer.')],
      ['info', el('span', {}, el('b', { text: 'No relay, by design: ' }), 'DragZone only transfers directly on your local network and never sends files through the internet. Networks that block device-to-device traffic can’t be traversed without extra configuration.')],
    ];

    return el('div', { class: 'modal wide', role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': 'troubleTitle' },
      el('div', { class: 'modal-head' },
        el('div', { class: 'modal-head-text' },
          el('h2', { class: 'modal-title', id: 'troubleTitle', text: 'Troubleshooting & diagnostics' }),
          el('div', { class: 'modal-desc', text: 'Why two computers may not see each other — and how to connect anyway.' }),
        ),
        modalCloseButton(),
      ),
      el('div', { class: 'modal-body' },
        buildDiagLive(),
        el('div', { class: 'diag-card' },
          el('div', { class: 'diag-title', text: 'Connect by address' }),
          form,
        ),
        el('div', { class: 'setting-group' },
          el('div', { class: 'setting-label', text: 'If the devices can’t find each other' }),
          el('ul', { class: 'tips' }, tips.map(([ic, body]) => el('li', {}, icon(ic), body))),
        ),
      ),
      el('div', { class: 'modal-foot', style: { justifyContent: 'space-between' } },
        copyDiagBtn,
        el('button', { class: 'btn secondary', type: 'button', onclick: () => setModal(null) }, 'Close'),
      ),
    );
  }

  // ---------------------------------------------------------------------------
  // Fatal screen
  // ---------------------------------------------------------------------------
  function showFatal(message, detail) {
    S.fatal = true;
    const root = $('fatalRoot');
    root.hidden = false;
    root.replaceChildren(el('div', { class: 'fatal-card' },
      icon('alert'),
      el('h1', { text: 'DragZone couldn’t start' }),
      el('p', { text: message || 'An unexpected error stopped the app from starting.' }),
      detail ? el('pre', { text: detail }) : null,
    ));
    $('promptRoot').hidden = true;
  }

  // ---------------------------------------------------------------------------
  // Events
  // ---------------------------------------------------------------------------
  function wireBackendEvents() {
    const r = rt();
    if (!r) return;
    r.EventsOn('peers', (list) => {
      S.peers = Array.isArray(list) ? list : [];
      ensureSelection();
      renderPeers();
      renderDropzone();
      if (S.modal === 'troubleshoot') updateDiagLive();
    });
    r.EventsOn('transfer', (t) => { if (t && t.id) applyTransfer(t); });
    r.EventsOn('offer', (o) => {
      if (!o || !o.transfer_id) return;
      S.offers.set(o.transfer_id, o);
      renderPrompt();
    });
    r.EventsOn('offer_closed', (c) => {
      if (!c || !c.transfer_id) return;
      S.offers.delete(c.transfer_id);
      renderPrompt();
    });
    r.EventsOn('pair_prompt', (p) => {
      if (!p || !p.session_id) return;
      S.prompts.set(p.session_id, p);
      renderPrompt();
    });
    r.EventsOn('pair_closed', (res) => {
      if (!res || !res.session_id) return;
      S.prompts.delete(res.session_id);
      renderPrompt();
      if (res.ok) {
        toast('success', 'Device verified', res.message || `${res.peer_name} is now verified.`);
      } else {
        const msg = res.message || 'Pairing was cancelled.';
        const declined = /declined/i.test(msg);
        toast(declined ? 'info' : 'warn', 'Verification didn\u2019t complete', msg);
      }
    });
    r.EventsOn('status', (st) => {
      S.status = st;
      renderHeader();
      renderDeviceCard();
      renderDropzone();
      if (S.modal === 'troubleshoot') updateDiagLive();
    });
    r.EventsOn('config', (cfg) => {
      S.config = cfg;
      applyTheme();
      renderDeviceCard();
      renderHeader();
      renderDropzone();
    });
    r.EventsOn('trusted', (list) => {
      S.trusted = Array.isArray(list) ? list : [];
      if (S.modal === 'settings' && S.modalRefs && S.modalRefs.fillTrusted) S.modalRefs.fillTrusted();
    });
    r.EventsOn('history_cleared', () => {
      for (const [id, t] of S.transfers) {
        if (TERMINAL.has(t.state)) S.transfers.delete(id);
      }
      S.order = S.order.filter((id) => S.transfers.has(id));
      renderActive();
      renderRecent();
    });
    r.EventsOn('update_available', (info) => {
      if (!info) return;
      S.update.info = info;
      S.update.checkError = null;
      if (info.available) S.update.error = null;
      renderUpdatePill();
      refreshUpdateModal();
      refreshUpdateSettingsUI();
    });
    r.EventsOn('update_progress', (p) => {
      if (!p) return;
      S.update.progress = p;
      S.update.busy = true;
      S.update.error = null;
      renderUpdatePill();
      refreshUpdateModal();
      refreshUpdateSettingsUI();
    });
  }

  // ---------------------------------------------------------------------------
  // Wiring static controls
  // ---------------------------------------------------------------------------
  function wireStaticControls() {
    $('updatePill').addEventListener('click', () => { if (S.update.info && S.update.info.available) setModal('update'); });
    $('btnSettings').addEventListener('click', () => setModal(S.modal === 'settings' ? null : 'settings'));
    $('btnTroubleshoot').addEventListener('click', () => setModal(S.modal === 'troubleshoot' ? null : 'troubleshoot'));
    $('btnEditName').addEventListener('click', () => setModal('settings'));
    $('connectForm').addEventListener('submit', (ev) => { ev.preventDefault(); }); // handled in bindConnectForm

    const copyAddr = () => {
      const addr = $('btnCopyAddr').dataset.addr;
      if (addr) copyText(addr, 'Address copied', 'Share this address so the other device can connect: ' + addr);
    };
    $('btnCopyAddr').addEventListener('click', copyAddr);
    $('statusPill').addEventListener('click', copyAddr);

    $('btnRefresh').addEventListener('click', async () => {
      const a = api(); if (!a) return;
      const btn = $('btnRefresh');
      btn.classList.add('spinning');
      try { await a.RefreshPeers(); } catch (e) { toast('error', 'Couldn\'t refresh devices', errText(e)); }
      setTimeout(() => btn.classList.remove('spinning'), 500);
    });

    $('btnBrowse').addEventListener('click', onBrowse);
    $('btnOpenFolder').addEventListener('click', async () => {
      const a = api(); if (!a) return;
      try { await a.OpenDownloadFolder(); } catch (e) { toast('error', 'Couldn\'t open the download folder', errText(e)); }
    });
    $('btnClearHistory').addEventListener('click', async () => {
      const a = api(); if (!a) return;
      try {
        await a.ClearHistory();
        toast('info', 'History cleared', 'Finished transfers were removed from the list.', { duration: 3000 });
      } catch (e) { toast('error', 'Couldn\'t clear history', errText(e)); }
    });

    // Collapsible connect-by-address form
    const connectForm = $('connectForm');
    const showConnect = (show) => {
      connectForm.hidden = !show;
      $('btnShowConnect').hidden = show;
      if (show) setTimeout(() => $('connectInput').focus(), 30);
    };
    $('btnShowConnect').addEventListener('click', () => showConnect(true));
    connectForm.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const a = api(); if (!a) return;
      const input = $('connectInput');
      const errEl = $('connectError');
      const btn = $('btnConnect');
      const raw = input.value.trim();
      errEl.hidden = true;
      if (!raw) { errEl.textContent = 'Enter the other device’s address first.'; errEl.hidden = false; input.focus(); return; }
      btn.classList.add('busy'); btn.textContent = 'Connecting…';
      try {
        const peer = await a.ConnectByAddress(raw);
        btn.classList.remove('busy'); btn.textContent = 'Connect';
        input.value = '';
        showConnect(false);
        S.selectedPeerId = peer.id;
        toast('success', `Connected to ${peer.name}`, `Selected as the destination for dropped files.`);
      } catch (e) {
        btn.classList.remove('busy'); btn.textContent = 'Connect';
        errEl.textContent = errText(e);
        errEl.hidden = false;
      }
    });
    $('connectInput').addEventListener('input', () => { $('connectError').hidden = true; });
  }

  // ---------------------------------------------------------------------------
  // Clock (countdowns + relative times)
  // ---------------------------------------------------------------------------
  function tick() {
    if (S.promptKey && S.promptKey.startsWith('offer:') && S.promptRefs) updateOfferCountdown(S.promptRefs);
    const now = Date.now();
    const sig = new Date().toDateString();
    if (now - S.lastRecentRender > 30000 && $('recentList') && $('recentList').querySelector('.recent-row')) renderRecent();
    S.lastRecentDay = sig;
  }

  // ---------------------------------------------------------------------------
  // Init
  // ---------------------------------------------------------------------------
  function waitForBindings(timeoutMs) {
    return new Promise((resolve) => {
      const start = Date.now();
      const check = () => {
        if (window.go && window.go.main && window.go.main.App && window.runtime) { resolve(true); return; }
        if (Date.now() - start > timeoutMs) { resolve(false); return; }
        setTimeout(check, 25);
      };
      check();
    });
  }

  async function init() {
    const ok = await waitForBindings(4000);
    if (!ok) {
      showFatal('DragZone’s backend is not reachable.', 'This window must be opened by the DragZone desktop application.');
      return;
    }
    try {
      const env = await rt().Environment();
      S.platform = (env && env.platform) || 'darwin';
    } catch (_) { S.platform = 'darwin'; }
    document.documentElement.dataset.platform = S.platform;

    wireBackendEvents();
    wireStaticControls();
    setupFileDrop();

    try { S.info = await api().AppInfo(); } catch (_) { /* optional */ }

    let st;
    try {
      st = await api().GetState();
    } catch (e) {
      const msg = errText(e);
      showFatal('The transfer engine could not start.', msg);
      return;
    }
    hydrate(st);
    applyTheme();
    try {
      const cached = await api().GetCachedUpdate();
      if (cached) S.update.info = cached;
    } catch (_) { /* optional */ }
    renderAll();
    setInterval(tick, 500);
    // Refresh status once after startup so discovery states are current.
    try { const fresh = await api().GetState(); S.status = fresh.status; S.peers = fresh.peers || S.peers; ensureSelection(); renderHeader(); renderDeviceCard(); renderPeers(); renderDropzone(); if (S.modal === 'troubleshoot') updateDiagLive(); } catch (_) {}
  }

  function describeUIError(e) {
    if (e == null) return 'Unknown error';
    const msg = e.message ? String(e.message) : errText(e);
    return e.stack ? `${msg}\n${e.stack}` : msg;
  }

  window.addEventListener('error', (ev) => {
    if (!S.fatal) showFatal('Something went wrong while drawing the interface.', describeUIError(ev.error || ev.message));
  });
  window.addEventListener('unhandledrejection', (ev) => {
    const reason = ev.reason;
    const text = describeUIError(reason);
    if (!S.fatal && /TypeError|ReferenceError|SyntaxError|is not/i.test(text)) showFatal('Something went wrong while drawing the interface.', text);
  });

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', () => { init().catch((e) => showFatal('Something went wrong while starting the interface.', describeUIError(e))); });
  else init().catch((e) => showFatal('Something went wrong while starting the interface.', describeUIError(e)));
})();
