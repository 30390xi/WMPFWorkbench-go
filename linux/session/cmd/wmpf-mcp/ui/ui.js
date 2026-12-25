'use strict';
(() => {
  const { h, render } = preact;
  const { useState, useEffect, useRef, useMemo } = preactHooks;
  const html = htm.bind(h);
  const DOMPurify = window.DOMPurify;

  const KEY_STORAGE = 'wmpf_workbench_key';
  const THEME_STORAGE = 'wmpf_workbench_theme';
  const AUTO_KEEPALIVE_STORAGE = 'wmpf_auto_keepalive';
  const PAGE_SIZE = 12;
  const SEARCH_PAGE_SIZE = 12;
  const PENDING_PHASES = ['starting', 'pending', 'scanned'];
  const TERMINAL_PHASES = ['saved', 'cancelled', 'expired', 'failed'];
  const PROVIDERS = { appstore: '应用宝', pcmgr: '电脑管家', gameassist: '手游助手', qqbrowser: 'QQ 浏览器', qq: 'QQ 浏览器' };
  const LOG_RESULT = { ok: '成功', error: '失败', cached: '缓存' };
  const THEME_OPTIONS = [
    { id: 'auto', label: '跟随系统' },
    { id: 'light', label: '浅色' },
    { id: 'dark', label: '深色' },
  ];
  const PAGE_META = {
    home: { title: '运行概览' },
    account: { title: '扫码与账号' },
    catalog: { title: '目录与搜索' },
    runtime: { title: '运行时与调试' },
    dynamic: { title: '动态分析' },
    tools: { title: 'MCP 工具' },
    logs: { title: '运行日志' },
    about: { title: '关于' },
  };
  const RUNTIME_TABS = ['overview', 'launch', 'window', 'cdp', 'events'];
  const DYNAMIC_TABS = ['userscript', 'wxapi', 'cloud', 'platform', 'route', 'scan'];
  function readInitialRoute() {
    let params;
    try { params = new URLSearchParams(window.location.search); } catch (e) { params = new URLSearchParams(); }
    const rawPage = params.get('page') || '';
    const page = rawPage !== 'home' && PAGE_META[rawPage] ? rawPage : 'home';
    const rawTab = params.get('tab') || '';
    const runtimeTab = RUNTIME_TABS.includes(rawTab) ? rawTab : 'overview';
    const dynamicTab = DYNAMIC_TABS.includes(rawTab) ? rawTab : 'userscript';
    return { page, runtimeTab: page === 'runtime' ? runtimeTab : 'overview', dynamicTab: page === 'dynamic' ? dynamicTab : 'userscript' };
  }
  function routeURL(page, runtimeTab, dynamicTab) {
    const params = new URLSearchParams();
    if (page && page !== 'home') {
      params.set('page', page);
      if (page === 'runtime') params.set('tab', runtimeTab || 'overview');
      if (page === 'dynamic') params.set('tab', dynamicTab || 'userscript');
    }
    const query = params.toString();
    return window.location.pathname + (query ? '?' + query : '');
  }
  const DEFAULT_CHANNELS = [
    { id: 'pcmgr', name: '电脑管家', available: true, default: true },
  ];
  const DEFAULT_SEARCH_SOURCES = [
    { value: 'yyb', label: '应用宝', available: true },
    { value: 'offline', label: '离线', available: true },
  ];
  const TOOL_GROUPS = [
    { id: 'all', label: '全部' },
    { id: 'account', label: '账号登录', test: n => n === 'login' || n === 'login_status' },
    { id: 'catalog', label: '目录与搜索', test: n => ['index', 'search_mini_programs', 'get_app_detail', 'package.resolve', 'route.list'].includes(n) },
    { id: 'runtime', label: '运行时与调试', test: n => /^(launch|runtime_status|start_runtime|close_runtime|set_window_visibility|confirm_phone_dialog|applet\.|route\.(navigate|guard)|cdp_|console\.|network$)/.test(n) },
    { id: 'dynamic', label: '动态分析', test: n => /^(userscript\.|wxapi\.|cloud_capture\.)/.test(n) },
    { id: 'package', label: '解包与导出', test: n => /^(decrypt_wxapkg|extract_api_surface|export_)/.test(n) },
    { id: 'engineering', label: '工程辅助', test: n => /^(scan\.|route\.|netlog$)/.test(n) },
  ];

  let accessKey = '';
  function rememberAccessKey(key) {
    accessKey = key;
    try { localStorage.setItem(KEY_STORAGE, key); } catch (e) { /* storage disabled */ }
    try { sessionStorage.setItem(KEY_STORAGE, key); } catch (e) { /* fallback */ }
  }
  function forgetAccessKey() {
    accessKey = '';
    try { localStorage.removeItem(KEY_STORAGE); } catch (e) { /* ignore */ }
    try { sessionStorage.removeItem(KEY_STORAGE); } catch (e) { /* ignore */ }
  }
  (function initKey() {
    const hash = window.location.hash.slice(1);
    if (hash) {
      history.replaceState(null, '', window.location.pathname + window.location.search);
      rememberAccessKey(hash);
      return;
    }
    try { accessKey = localStorage.getItem(KEY_STORAGE) || sessionStorage.getItem(KEY_STORAGE) || ''; } catch (e) { accessKey = ''; }
    if (accessKey) {
      try { localStorage.setItem(KEY_STORAGE, accessKey); } catch (e) { /* ignore */ }
    }
  })();

  class ApiError extends Error {
    constructor(message, extra) {
      super(message);
      Object.assign(this, extra || {});
    }
  }

  async function api(action, args = {}) {
    let response;
    try {
      response = await fetch('/api/' + action, {
        method: 'POST',
        headers: { Authorization: 'Bearer ' + accessKey, 'Content-Type': 'application/json' },
        body: JSON.stringify(args || {}),
      });
    } catch (err) {
      throw new ApiError('无法连接本机工作台，请确认服务仍在运行。');
    }
    if (response.status === 401) {
      throw new ApiError('访问密钥无效或已过期，请重新打开私有链接。', { unauthorized: true });
    }
    const ctype = response.headers.get('Content-Type') || '';
    if (!ctype.includes('application/json')) {
      throw new ApiError('工作台返回了非 JSON 响应。');
    }
    let data;
    try { data = await response.json(); } catch (err) { throw new ApiError('工作台响应解析失败。'); }
    if (action === 'search_mini_programs' && data && data.grade === 'blocked') {
      const hint = data.error || data.reason || data.hint || '当前搜索来源暂不可用，请检查账号或网络状态。';
      throw new ApiError(hint, { data });
    }
    if (!response.ok || (data && (data.grade === 'blocked' || data.grade === 'unavailable'))) {
      const message = (data && (data.error || data.reason || data.hint)) || '服务暂时不可用，请稍后重试。';
      throw new ApiError(message, { data });
    }
    return data;
  }

  function providerLabel(value) {
    const key = String(value || '').toLowerCase();
    return PROVIDERS[key] || value || '未知渠道';
  }

  function formatTime(value) {
    if (value == null || value === '' || value === 0 || value === '0') return '—';
    let date;
    if (typeof value === 'number') date = new Date(value < 1e12 ? value * 1000 : value);
    else date = new Date(value);
    if (Number.isNaN(date.getTime())) return String(value);
    const pad = n => String(n).padStart(2, '0');
    return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
  }

  function formatClock(value) {
    if (!value) return '--:--:--';
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return String(value);
    const pad = n => String(n).padStart(2, '0');
    const now = new Date();
    const clock = `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
    if (date.toDateString() === now.toDateString()) return clock;
    return `${pad(date.getMonth() + 1)}-${pad(date.getDate())} ${clock}`;
  }

  function logText(item) {
    if (!item) return '';
    return String(item.message || item.tool || '');
  }

  function formatSize(bytes) {
    const n = Number(bytes || 0);
    if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
    if (n >= 1024) return Math.round(n / 1024) + ' KB';
    return n + ' B';
  }

  function formatMs(ms) {
    const n = Number(ms || 0);
    if (n >= 1000) return (n / 1000).toFixed(2) + ' s';
    return Math.round(n) + ' ms';
  }

  function formatCountdown(seconds) {
    const s = Math.max(0, Number(seconds || 0));
    return String(Math.floor(s / 60)).padStart(2, '0') + ':' + String(s % 60).padStart(2, '0');
  }

  function accountBadge(user) {
    if (!user) return { label: '读取中', tone: 'badge-muted' };
    switch (user.state) {
      case 'valid': return { label: user.online ? '在线' : '本地有效', tone: 'badge-ok' };
      case 'expired': return { label: '已过期', tone: 'badge-warn' };
      case 'revoked': return { label: '已失效', tone: 'badge-bad' };
      case 'none': return { label: '未登录', tone: 'badge-muted' };
      case 'unknown': return { label: '状态未知', tone: 'badge-muted' };
      case 'offline': return { label: '离线', tone: 'badge-muted' };
      case 'unconfirmed': return { label: '未确认当前账号', tone: 'badge-warn' };
      default: return { label: user.state || '未知', tone: 'badge-muted' };
    }
  }

  function safeQRImage(result) {
    const raw = String((result && result.qr_image) || '').trim();
    return /^data:image\/(?:jpeg|png);base64,[A-Za-z0-9+/=\s]+$/i.test(raw) ? raw : '';
  }

  function descriptionHTML(text) {
    const escaped = String(text || '')
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/\n/g, '<br>');
    return DOMPurify.sanitize(escaped, { ALLOWED_TAGS: ['br'], ALLOWED_ATTR: [] });
  }

  function classifyTool(tool) {
    for (const group of TOOL_GROUPS) {
      if (group.id !== 'all' && group.test(tool.name)) return group;
    }
    return { id: 'other', label: '其他' };
  }

  function Icon({ name, size = 18, stroke = 1.8, className = '' }) {
    const ref = useRef(null);
    useEffect(() => {
      const host = ref.current;
      if (!host) return;
      host.replaceChildren();
      const lucide = window.lucide;
      const data = lucide && lucide.icons && lucide.icons[name];
      if (!data) return;
      const svg = lucide.createElement(data);
      svg.setAttribute('width', String(size));
      svg.setAttribute('height', String(size));
      svg.setAttribute('stroke-width', String(stroke));
      svg.setAttribute('class', 'icon ' + className);
      svg.setAttribute('aria-hidden', 'true');
      host.appendChild(svg);
    }, [name, size, stroke, className]);
    return html`<span class=${'icon-wrap ' + className} ref=${ref}></span>`;
  }

  function ToastStack({ toasts, dismiss }) {
    return html`
      <div class="toast-stack" role="status" aria-live="polite">
        ${toasts.map(item => html`
          <div key=${item.id} class=${'toast ' + item.tone} onClick=${() => dismiss(item.id)}>
            <${Icon} name=${item.tone === 'ok' ? 'CircleCheck' : item.tone === 'error' ? 'CircleAlert' : 'Info'} size=${18} />
            <span>${item.message}</span>
          </div>
        `)}
      </div>
    `;
  }

  function Dropdown({ id, value, options, onChange, disabled, ariaLabel, className }) {
    const [open, setOpen] = useState(false);
    const rootRef = useRef(null);
    useEffect(() => {
      if (!open) return;
      const onPointer = event => {
        if (rootRef.current && !rootRef.current.contains(event.target)) setOpen(false);
      };
      const onKey = event => { if (event.key === 'Escape') setOpen(false); };
      document.addEventListener('mousedown', onPointer);
      document.addEventListener('keydown', onKey);
      return () => {
        document.removeEventListener('mousedown', onPointer);
        document.removeEventListener('keydown', onKey);
      };
    }, [open]);
    useEffect(() => { if (disabled && open) setOpen(false); }, [disabled, open]);
    const list = options || [];
    const current = list.find(option => option.value === value) || list[0] || { value: '', label: '—' };
    return html`
      <div class=${'dropdown' + (open ? ' open' : '') + (disabled ? ' disabled' : '') + (className ? ' ' + className : '')} ref=${rootRef}>
        <button type="button" id=${id} class="dropdown-toggle" disabled=${disabled}
          aria-haspopup="listbox" aria-expanded=${open ? 'true' : 'false'} aria-label=${ariaLabel || current.label}
          onClick=${() => setOpen(prev => !prev)}>
          <span class="dropdown-value">${current.label}</span>
          <${Icon} name="ChevronDown" size=${15} />
        </button>
        ${open && html`
          <div class="dropdown-menu" role="listbox" aria-label=${ariaLabel || '选项'}>
            ${list.map(option => html`
              <button key=${option.value} type="button" role="option"
                class=${'dropdown-item' + (option.value === current.value ? ' selected' : '')}
                aria-selected=${option.value === current.value ? 'true' : 'false'}
                onClick=${() => {
                  setOpen(false);
                  if (option.value !== current.value) onChange(option.value);
                }}>
                <span>${option.label}</span>
                ${option.value === current.value && html`<${Icon} name="Check" size=${14} />`}
              </button>
            `)}
          </div>
        `}
      </div>
    `;
  }

  function Modal({ title, onClose, children, footer, wide }) {
    useEffect(() => {
      const handler = event => { if (event.key === 'Escape') onClose(); };
      window.addEventListener('keydown', handler);
      return () => window.removeEventListener('keydown', handler);
    }, [onClose]);
    return html`
      <div class="modal-backdrop" onMouseDown=${event => { if (event.target === event.currentTarget) onClose(); }}>
        <div class=${'modal' + (wide ? ' wide' : '')} role="dialog" aria-modal="true" aria-label=${title}>
          <div class="modal-head">
            <h3>${title}</h3>
            <button type="button" class="icon-btn" aria-label="关闭" onClick=${onClose}><${Icon} name="X" size=${18} /></button>
          </div>
          <div class="modal-body">${children}</div>
          ${footer && html`<div class="modal-foot">${footer}</div>`}
        </div>
      </div>
    `;
  }

  function Brand() {
    return html`
      <div class="brand">
        <img class="brand-icon" src="/app_icon.jpg" alt="荧惑安全" width="40" height="40" />
        <div class="brand-text">
          <div class="brand-name">小程序工作台</div>
          <div class="brand-row"><span class="brand-tag">荧惑安全</span><span class="brand-sub">WMPF / MCP</span></div>
        </div>
      </div>
    `;
  }

  const NAV_GROUPS = [
    {
      label: '工作台',
      items: [
        { id: 'home', label: '运行概览', icon: 'LayoutDashboard' },
        { id: 'account', label: '扫码与账号', icon: 'QrCode' },
        { id: 'catalog', label: '目录与搜索', icon: 'Compass' },
      ],
    },
    {
      label: '分析',
      items: [
        { id: 'runtime', label: '运行时与调试', icon: 'Monitor' },
        { id: 'dynamic', label: '动态分析', icon: 'Bug' },
        { id: 'tools', label: 'MCP 工具', icon: 'Wrench' },
        { id: 'logs', label: '运行日志', icon: 'ScrollText' },
      ],
    },
    {
      label: '系统',
      items: [
        { id: 'about', label: '关于', icon: 'Info' },
      ],
    },
  ];

  function Sidebar({ page, navigate, overview, account, theme, toggleTheme, open, close, onQuit }) {
    const tools = (overview && overview.tools) || [];
    const enabledCount = tools.filter(t => t.enabled).length;
    const user = account && account.data;
    const badge = accountBadge(user);
    const navBadge = id => id === 'tools' && tools.length ? `${enabledCount}/${tools.length}` : id === 'account' && user && user.nickname ? '●' : '';
    return html`
      ${open && html`<div class="sidebar-backdrop open" onClick=${close}></div>`}
      <aside class=${'sidebar' + (open ? ' open' : '')} aria-label="工作台导航">
        <${Brand} />
        <nav class="nav" aria-label="页面">
          ${NAV_GROUPS.map(group => html`
            <div key=${group.label} class="nav-group">
              <div class="nav-label">${group.label}</div>
              ${group.items.map(item => html`
                <button key=${item.id} type="button" class=${'nav-item' + (page === item.id ? ' active' : '')}
                  onClick=${() => navigate(item.id)} aria-current=${page === item.id ? 'page' : null}>
                  <${Icon} name=${item.icon} size=${18} />
                  <span>${item.label}</span>
                  ${navBadge(item.id) && html`<span class="nav-badge">${navBadge(item.id)}</span>`}
                </button>
              `)}
            </div>
          `)}
        </nav>
        <div class="nav-group">
          <div class="nav-label">当前状态</div>
          <div class="service-chip" title="MCP 服务状态">
            <span class=${'dot ' + (overview ? 'ok' : 'bad')}></span>
            <span>${overview ? 'MCP 服务在线' : '正在连接服务'}</span>
          </div>
          <div class="service-chip" title="本机账号状态">
            <span class=${'dot ' + (badge.tone === 'badge-ok' ? 'ok' : '')}></span>
            <span>${user && user.nickname ? user.nickname : badge.label}</span>
          </div>
        </div>
        <div class="sidebar-foot">
          <div class="sidebar-actions">
            <button type="button" class="sidebar-btn" onClick=${toggleTheme}>
              <${Icon} name=${theme === 'dark' ? 'Sun' : 'Moon'} size=${16} />
              <span>${theme === 'dark' ? '浅色' : '深色'}</span>
            </button>
            <button type="button" class="sidebar-btn danger" onClick=${onQuit}>
              <${Icon} name="LogOut" size=${16} />
              <span>退出</span>
            </button>
          </div>
        </div>
      </aside>
    `;
  }

  function Topbar({ page, onRefresh, refreshing, onMenu, onQuit }) {
    const meta = PAGE_META[page] || PAGE_META.home;
    return html`
      <header class="topbar">
        <div class="topbar-left">
          <button type="button" class="icon-btn mobile-toggle" aria-label="打开导航" onClick=${onMenu}>
            <${Icon} name="Menu" size=${19} />
          </button>
          <div class="topbar-title">
            <h1>${meta.title}</h1>
          </div>
        </div>
        <div class="topbar-actions">
          <button type="button" class="btn btn-outline btn-sm" onClick=${onRefresh} disabled=${refreshing}>
            <${Icon} name="RefreshCw" size=${15} className=${refreshing ? 'spin' : ''} />
            <span>${refreshing ? '刷新中' : '刷新'}</span>
          </button>
          <button type="button" class="icon-btn" onClick=${onQuit} aria-label="退出工作台" title="退出工作台">
            <${Icon} name="LogOut" size=${18} />
          </button>
        </div>
      </header>
    `;
  }

  function StatCard({ icon, tone, label, value, hint, onClick }) {
    return html`
      <div class=${'stat-card' + (onClick ? ' clickable' : '')} onClick=${onClick} role=${onClick ? 'button' : null} tabindex=${onClick ? 0 : null}
        onKeyDown=${onClick ? e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); onClick(); } } : null}>
        <div class=${'stat-icon ' + (tone || '')}><${Icon} name=${icon} size=${20} /></div>
        <div class="stat-meta">
          <div class="stat-label">${label}</div>
          <div class="stat-value" title=${String(value)}>${value}</div>
          <div class="stat-hint" title=${String(hint || '')}>${hint || ''}</div>
        </div>
      </div>
    `;
  }

  function HomePage({ account, accountLoading, checking, home, overview, runtime, environment, onRefresh, onCheckAccount, navigate, onCopyConfig, onOpenDetail, onRebuild, toast, handleAuthError }) {
    const [serviceDiag, setServiceDiag] = useState(null);
    const [serviceBusy, setServiceBusy] = useState(false);
    const runServiceDiag = async () => {
      setServiceBusy(true);
      try {
        const data = await api('service-status');
        setServiceDiag(data);
        toast('服务状态已刷新');
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setServiceBusy(false); }
    };
    const user = (account && account.data) || null;
    const badge = accountBadge(user);
    const stats = home.stats;
    const recent = home.recent || [];
    const tools = (overview && overview.tools) || [];
    const enabledTools = tools.filter(t => t.enabled).length;
    const service = (user && user.login_service) || {};
    const logs = ((overview && overview.log) || []).slice().reverse().slice(0, 5);
    const heroName = (user && (user.nickname || user.openid || user.identity)) || badge.label;
    const accounts = (user && user.accounts) || [];
    const onlineAccounts = accounts.filter(acc => acc.online).length;
    const rt = (runtime && runtime.data) || {};
    const env = environment || null;
    const runtimeReady = tools.some(t => t.name === 'launch');
    return html`
      <div class="page-head">
        <p>账号、登录服务、本地索引与 MCP 工具状态一览，所有数据都留在本机工作台。</p>
        <div class="actions-row">
          <button type="button" class="btn btn-primary btn-sm" onClick=${() => navigate('account')}>
            <${Icon} name="QrCode" size=${15} />扫码登录
          </button>
        </div>
      </div>

      ${env && env.host_configured && !env.runtime_present && html`
        <div class="alert info">
          <${Icon} name="Info" size=${17} />
          <span>未检测到 Linux 运行时目录 <span class="mono">${env.runtime_dir || '（未配置）'}</span>。账号登录、目录检索、导出与离线解密不受影响；运行时与调试工具需要安装 RadiumWMPF，或用 <span class="mono">-runtime</span> 指定运行时目录。</span>
        </div>
      `}

      <div class="stat-grid">
        <${StatCard} icon="ShieldCheck" tone="" label="当前账号" value=${heroName}
          hint=${`${badge.label}${user && user.provider ? ' · ' + providerLabel(user.provider) : ''}`} onClick=${() => navigate('account')} />
        <${StatCard} icon="Package" tone="blue" label="本地小程序" value=${stats ? String(stats.app_count) : '—'}
          hint=${stats ? `${stats.total_packages || 0} 个包 · ${formatSize(stats.total_pkg_bytes)}` : '正在读取本机索引'} onClick=${() => navigate('catalog')} />
        <${StatCard} icon="Wrench" tone="violet" label="MCP 工具" value=${overview ? `${enabledTools} / ${tools.length}` : '—'}
          hint="点击管理已启用工具" onClick=${() => navigate('tools')} />
        <${StatCard} icon="Server" tone="amber" label="登录服务" value=${service.running ? '在线' : '未启动'}
          hint=${service.running ? `${service.version || 'wx-dump'}${service.protocol ? ' · 协议 ' + service.protocol : ''}` : '打开账号页后自动启动'} onClick=${() => navigate('account')} />
      </div>

      <div class="grid-2">
        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="CircleUserRound" size=${18} />当前账号</div>
                <div class="card-sub">有效期来自本机保存的登录记录，每五分钟自动刷新。</div>
              </div>
              <span class=${'badge ' + badge.tone}>${badge.label}</span>
            </div>
            ${accountLoading && !user ? html`
              <div class="skeleton sk-46 mb-3"></div>
              <div class="skeleton sk-150"></div>
            ` : html`
              <div class="account-hero">
                <div class="avatar">${String(heroName).slice(0, 1).toUpperCase()}</div>
                <div class="min-w-0">
                  <div class="account-hero-name">${heroName}</div>
                  <div class="account-hero-sub">${user && user.provider ? providerLabel(user.provider) : '尚未选择登录渠道'}${user && user.identity ? ' · ' + user.identity : ''}</div>
                </div>
              </div>
              <div class="info-list">
                <div class="info-row"><span class="info-label">登录渠道</span><span class="info-value">${user && user.provider ? providerLabel(user.provider) : '—'}</span></div>
                <div class="info-row"><span class="info-label">账号标识</span><span class="info-value mono">${(user && user.identity) || '—'}</span></div>
                <div class="info-row"><span class="info-label">到期时间</span><span class="info-value">${formatTime(user && (user.expiry || user.expires_at))}</span></div>
                <div class="info-row"><span class="info-label">在线检查</span><span class="info-value">${user && user.checked_online ? (user.online ? '在线' : '离线') : '未检查'}</span></div>
                <div class="info-row"><span class="info-label">已保存账号</span><span class="info-value">${accounts.length} 个${onlineAccounts ? `（${onlineAccounts} 个在线）` : ''}</span></div>
              </div>
              <div class="actions-row mt-4">
                <button type="button" class="btn btn-outline btn-sm" onClick=${onCheckAccount} disabled=${checking}>
                  <${Icon} name=${checking ? 'LoaderCircle' : 'RefreshCw'} size=${15} className=${checking ? 'spin' : ''} />
                  ${checking ? '检查中…' : '检查账号'}
                </button>
                <button type="button" class="btn btn-ghost btn-sm" onClick=${() => navigate('account')}>
                  管理账号<${Icon} name="ChevronRight" size=${15} />
                </button>
              </div>
            `}
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Layers" size=${18} />本地索引</div>
                <div class="card-sub">${stats ? `更新于 ${formatTime(stats.generated_at)}` : '正在读取索引状态'}</div>
              </div>
              <div class="actions-row">
                <button type="button" class="btn btn-ghost btn-sm" onClick=${() => navigate('catalog')}>查看全部<${Icon} name="ChevronRight" size=${15} /></button>
              </div>
            </div>
            ${recent.length ? html`
              <div>
                ${recent.map(app => html`
                  <button key=${app.appid} type="button" class="recent-item recent-btn"
                    onClick=${() => onOpenDetail(app, false)}>
                    <span class="tile">${String(app.name || '小').slice(0, 1)}</span>
                    <span class="recent-meta"><b>${app.name || '未命名小程序'}</b><small>${app.appid}</small></span>
                    <span class="badge badge-muted">${app.package_count || 0} 个包</span>
                  </button>
                `)}
              </div>
            ` : html`
              <div class="empty">
                <${Icon} name="FolderOpen" size=${20} />
                <span>本机索引暂时为空，可以到目录页重建索引。</span>
              </div>
            `}
          </section>
        </div>

        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Terminal" size=${18} />服务与连接</div>
                <div class="card-sub">HTTP 与工作台共享账号和工具设置，stdio 使用独立进程。</div>
              </div>
              <span class="badge badge-ok">MCP</span>
            </div>
            <div class="info-list mb-3">
              <div class="info-row"><span class="info-label">登录服务</span><span class="info-value">${service.running ? '在线' : '未启动'}${service.version ? ' · ' + service.version : ''}${service.protocol ? ' · 协议 ' + service.protocol : ''}</span></div>
              <div class="info-row"><span class="info-label">服务地址</span><span class="info-value mono">${service.url || '—'}</span></div>
              <div class="info-row"><span class="info-label">已保存账号</span><span class="info-value">${accounts.length} 个</span></div>
              <div class="info-row"><span class="info-label">MCP 地址</span><span class="info-value mono">${(overview && overview.url) || '正在读取…'}</span></div>
              <div class="info-row"><span class="info-label">运行时宿主</span><span class="info-value">${runtimeReady ? `${runtimeHostLabel(rt.host || 'stopped')}${rt.appid ? ' · ' + rt.appid : ''}` : '未加载（-host ""）'}</span></div>
              <div class="info-row"><span class="info-label">显示环境</span><span class="info-value mono">${env ? (env.display || '未配置') : '正在读取…'}</span></div>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-primary btn-sm" onClick=${() => onCopyConfig('http')}>
                <${Icon} name="Copy" size=${15} />复制 HTTP 配置
              </button>
              <button type="button" class="btn btn-outline btn-sm" onClick=${() => onCopyConfig('stdio')}>
                <${Icon} name="Terminal" size=${15} />复制 stdio 配置
              </button>
              <button type="button" class="btn btn-outline btn-sm" onClick=${() => navigate('runtime')}>
                <${Icon} name="Monitor" size=${15} />运行时与调试
              </button>
            </div>
            <p class="qr-hint mt-3">HTTP 配置包含保存在本机 profile 目录的访问密钥，重启后保持不变；请只粘贴到可信客户端。</p>
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="ServerCog" size=${18} />服务与端口</div>
                <div class="card-sub">工作台与 MCP 共用一个进程和监听地址，端口/绑定在启动时确定，运行时不能热改（改监听会断开当前页面）。此处只读展示当前配置并提供安全的状态诊断。</div>
              </div>
              <span class="badge badge-ok">进程在线</span>
            </div>
            ${(() => {
              const svc = (environment && environment.service) || {};
              return html`
                <div class="info-list mb-3">
                  <div class="info-row"><span class="info-label">工作台监听</span><span class="info-value mono">${svc.listen_addr || '—'}</span></div>
                  <div class="info-row"><span class="info-label">MCP 绑定</span><span class="info-value mono">${svc.mcp_bind || '—'}${svc.public ? '（允许局域网）' : '（仅本机）'}</span></div>
                  <div class="info-row"><span class="info-label">MCP 地址</span><span class="info-value mono">${svc.mcp_url || ((overview && overview.url) || '—')}</span></div>
                  <div class="info-row"><span class="info-label">登录服务端口</span><span class="info-value mono">${svc.login_port || '—'}</span></div>
                  <div class="info-row"><span class="info-label">调试桥端口</span><span class="info-value mono">${svc.target_port || '—'} / ${svc.cdp_port || '—'}</span></div>
                  <div class="info-row"><span class="info-label">MCP 总开关</span><span class="info-value">${overview && overview.mcp_enabled === false ? '已关闭' : '已开启'}</span></div>
                </div>
              `;
            })()}
            <div class="actions-row">
              <button type="button" class="btn btn-outline btn-sm" onClick=${runServiceDiag} disabled=${serviceBusy}>
                <${Icon} name=${serviceBusy ? 'LoaderCircle' : 'HeartPulse'} size=${15} className=${serviceBusy ? 'spin' : ''} />${serviceBusy ? '诊断中…' : '服务状态诊断'}
              </button>
              <button type="button" class="btn btn-ghost btn-sm" onClick=${() => onCopyConfig('http')}><${Icon} name="Copy" size=${14} />复制 HTTP 配置</button>
              <button type="button" class="btn btn-ghost btn-sm" onClick=${() => navigate('tools')}><${Icon} name="Wrench" size=${14} />管理 MCP 工具</button>
            </div>
            ${serviceDiag && html`
              <div class="surface-grid mt-3">
                <div class="surface-cell"><span>工作台</span><b>${serviceDiag.workbench || '—'}</b></div>
                <div class="surface-cell"><span>MCP 服务</span><b>${serviceDiag.mcp && serviceDiag.mcp.enabled === false ? '已关闭' : '运行中'}</b></div>
                <div class="surface-cell"><span>已加载工具</span><b>${serviceDiag.mcp && serviceDiag.mcp.tools != null ? serviceDiag.mcp.tools : '—'}</b></div>
                <div class="surface-cell"><span>运行时宿主</span><b>${serviceDiag.runtime && serviceDiag.runtime.loaded ? '已加载' : '未加载'}</b></div>
              </div>
              <p class="qr-hint mt-2">诊断时间：${formatTime(serviceDiag.checked_at)}。本诊断只读取本机进程状态，不会启动、停止或重启任何服务。</p>
            `}
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="ListChecks" size=${18} />最近操作</div>
                <div class="card-sub">仅保留本次工作台进程最近 400 条运行日志。</div>
              </div>
              <button type="button" class="btn btn-ghost btn-sm" onClick=${() => navigate('logs')}>全部日志<${Icon} name="ChevronRight" size=${15} /></button>
            </div>
            ${logs.length ? html`
              <div class="recent-log-list">
                ${logs.map((log, index) => html`
                  <div key=${index} class="recent-log-row">
                    <span class=${'log-dot ' + (log.result || 'ok')}></span>
                    <span class="recent-log-message">${logText(log)}</span>
                    <span class="log-item-time">${formatClock(log.time)}</span>
                  </div>
                `)}
              </div>
            ` : html`<div class="empty"><${Icon} name="ScrollText" size=${20} /><span>暂无运行日志</span></div>`}
          </section>
        </div>
      </div>
    `;
  }

  function AccountPage({ account, accountLoading, checking, channels, channel, onChannelChange, login, remaining, onStartLogin, onCancelLogin, onCheckAccount, onSelectAccount, onDeleteAccount, onRefreshAccount, onOpenChannels, autoKeepalive, onToggleAutoKeepalive }) {
    const user = (account && account.data) || null;
    const badge = accountBadge(user);
    const accounts = (user && user.accounts) || [];
    const pending = PENDING_PHASES.includes(login.phase);
    const scanned = login.phase === 'scanned';
    const qr = login.qrImage;
    const terminal = TERMINAL_PHASES.includes(login.phase);
    const progress = login.ttl > 0 ? Math.min(100, Math.round((remaining / login.ttl) * 100)) : 0;
    const statusMap = {
      starting: '正在生成二维码…',
      pending: '等待微信扫码',
      scanned: '已扫码，请在手机上确认',
      saved: '登录成功，账号已保存到本机',
      cancelled: '登录已取消',
      expired: '二维码已过期',
      failed: login.error || '登录失败，未保存新会话',
    };
    const activeChannel = (channels || []).find(c => c.id === channel);
    const service = (user && user.login_service) || {};
    return html`
      <div class="page-head">
        <p>使用微信扫码登录，或管理本机已保存的多个渠道账号。切换账号后，后续启动、检索和导出使用所选账号。</p>
        <div class="actions-row">
          <label class="check" title="每 5 分钟自动调用 keepalive 刷新当前账号状态，关闭后仅定时读取本地状态">
            <input type="checkbox" checked=${!!autoKeepalive} onChange=${e => onToggleAutoKeepalive(e.target.checked)} />自动保活（每 5 分钟）
          </label>
          <button type="button" class="btn btn-outline btn-sm" onClick=${onRefreshAccount} disabled=${accountLoading}>
            <${Icon} name="RefreshCw" size=${15} className=${accountLoading ? 'spin' : ''} />刷新
          </button>
          <button type="button" class="btn btn-primary btn-sm" onClick=${onCheckAccount} disabled=${checking}>
            <${Icon} name=${checking ? 'LoaderCircle' : 'ShieldCheck'} size=${15} className=${checking ? 'spin' : ''} />
            ${checking ? '检查中…' : '检查账号'}
          </button>
        </div>
      </div>

      <div class="account-layout">
        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="CircleUserRound" size=${18} />当前账号</div>
                <div class="card-sub">${user && user.checked_online ? '已向服务端确认会话状态' : '本地记录；点击「检查账号」可刷新在线状态'}</div>
              </div>
              <span class=${'badge ' + badge.tone}>${badge.label}</span>
            </div>
            <div class="account-hero">
              <div class="avatar">${String((user && (user.nickname || user.openid || user.identity)) || '?').slice(0, 1).toUpperCase()}</div>
              <div class="min-w-0">
                <div class="account-hero-name">${(user && (user.nickname || user.openid || user.identity)) || badge.label}</div>
                <div class="account-hero-sub">${user && user.provider ? providerLabel(user.provider) : '尚未登录'}</div>
              </div>
            </div>
            <div class="info-list">
              <div class="info-row"><span class="info-label">登录渠道</span><span class="info-value">${user && user.provider ? providerLabel(user.provider) : '—'}</span></div>
              <div class="info-row"><span class="info-label">账号标识</span><span class="info-value mono">${(user && user.identity) || '—'}</span></div>
              <div class="info-row"><span class="info-label">昵称</span><span class="info-value">${(user && user.nickname) || '—'}</span></div>
              <div class="info-row"><span class="info-label">到期时间</span><span class="info-value">${formatTime(user && (user.expiry || user.expires_at))}</span></div>
              <div class="info-row"><span class="info-label">登录服务</span><span class="info-value">${service.running ? '运行中' + (service.error ? '（异常）' : '') : '未启动'}</span></div>
              <div class="info-row"><span class="info-label">服务地址</span><span class="info-value mono">${service.url || '—'}</span></div>
              <div class="info-row"><span class="info-label">服务版本</span><span class="info-value">${service.running ? [service.version, service.protocol ? '协议 ' + service.protocol : ''].filter(Boolean).join(' · ') || '—' : '—'}</span></div>
            </div>
            ${(account.error || service.error) && html`<div class="alert mt-3"><${Icon} name="CircleAlert" size=${16} /><span>${account.error || service.error}</span></div>`}
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="KeyRound" size=${18} />已保存账号</div>
                <div class="card-sub">共 ${accounts.length} 个本机账号；删除只移除本机保存的登录记录。</div>
              </div>
              <span class="badge badge-muted">${accounts.length} 个</span>
            </div>
            ${accountLoading && !user ? html`
              <div class="skeleton sk-76"></div>
            ` : accounts.length ? html`
              <div>
                ${accounts.map(acc => html`
                  <div key=${acc.id || acc.openid || acc.identity} class="account-row">
                    <div class="avatar sm">${String(acc.nickname || acc.id || '?').slice(0, 1).toUpperCase()}</div>
                    <div class="account-main">
                      <div class="account-name">
                        <span>${acc.nickname || acc.id || '未命名账号'}</span>
                        ${acc.current && html`<span class="badge badge-brand">当前</span>`}
                        <span class=${'badge ' + (acc.online ? 'badge-ok' : 'badge-muted')}>${acc.online ? '在线' : '离线'}</span>
                      </div>
                      <div class="account-meta">${providerLabel(acc.provider)} · ${acc.identity || acc.id || '-'}</div>
                    </div>
                    <div class="account-actions">
                      ${!acc.current && html`
                        <button type="button" class="btn btn-outline btn-sm" onClick=${() => onSelectAccount(acc)}>
                          <${Icon} name="Repeat2" size=${14} />切换
                        </button>
                      `}
                      <button type="button" class="icon-btn" onClick=${() => onDeleteAccount(acc)} aria-label="删除账号" title="删除账号">
                        <${Icon} name="Trash2" size=${16} />
                      </button>
                    </div>
                  </div>
                `)}
              </div>
            ` : html`
              <div class="empty">
                <${Icon} name="UserRound" size=${20} />
                <span>暂无已保存账号，可以在右侧生成二维码扫码登录。</span>
              </div>
            `}
          </section>
        </div>

        <section class="card qr-card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="QrCode" size=${18} />微信扫码登录</div>
              <div class="card-sub">在微信中确认授权后，账号会自动保存到本机。</div>
            </div>
            <span class="badge badge-muted">${activeChannel ? activeChannel.name : providerLabel(channel)}</span>
          </div>
          <div class="qr-body">
            <div class="field">
              <label class="label" for="channelSelect">登录渠道</label>
              <${Dropdown} id="channelSelect" value=${channel} ariaLabel="登录渠道"
                options=${(channels || []).map(item => ({ value: item.id, label: (item.name || providerLabel(item.id)) + (item.default ? '（默认）' : '') }))}
                onChange=${onChannelChange} />
              <span class="field-hint">正在等待扫码时切换渠道，会自动取消当前二维码并用新渠道重新生成。</span>
            </div>

            ${login.phase === 'saved' ? html`
              <div class="qr-frame done qr-success-frame">
                <div class="qr-success">
                  <${Icon} name="CircleCheck" size=${30} />
                  <b>登录成功</b>
                  <span>${login.nickname || login.channel || '账号'} 已保存到本机</span>
                  <span class="muted">${login.provider ? providerLabel(login.provider) : ''}${login.identity ? ' · ' + login.identity : ''}</span>
                </div>
              </div>
            ` : html`
              <div class=${'qr-frame' + (scanned ? ' scanned' : '') + (login.phase === 'failed' ? ' failed' : '')}>
                ${(login.phase === 'pending' || scanned) && qr ? html`
                  <img class="qr-img" src=${qr} alt="微信登录二维码" width="236" height="236" />
                  ${scanned && html`
                    <div class="qr-overlay">
                      <${Icon} name="CheckCheck" size=${28} />
                      <span>已扫码<br />请在手机上确认登录</span>
                    </div>
                  `}
                ` : html`
                  <div class="qr-placeholder">
                    ${pending && login.phase === 'starting' ? html`<span class="spinner"></span><span>正在请求二维码…</span>` : html`
                      <${Icon} name=${login.phase === 'failed' || login.phase === 'expired' ? 'CircleAlert' : 'QrCode'} size=${28} />
                      <span>${login.phase === 'failed' ? '二维码生成失败' : login.phase === 'expired' ? '二维码已过期' : login.phase === 'cancelled' ? '已取消登录' : '选择渠道后生成二维码'}</span>
                    `}
                  </div>
                `}
              </div>
            `}

            <div class="qr-status" role="status">
              <strong class=${login.phase === 'failed' || login.phase === 'expired' ? 'status-bad' : ''}>${statusMap[login.phase] || '选择渠道后生成二维码'}</strong>
              ${(login.phase === 'pending' || scanned) && html`<span class="muted mono text-sm">${formatCountdown(remaining)}</span>`}
            </div>

            ${(login.phase === 'pending' || scanned) && html`
              <progress class="qr-progress" value=${progress} max="100" aria-label="二维码有效期"></progress>
            `}

            ${login.phase === 'failed' && login.error && html`
              <div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${login.error}</span></div>
            `}

            ${login.phase === 'saved' ? html`
              <div class="actions-row">
                <button type="button" class="btn btn-outline" onClick=${onStartLogin} disabled=${accountLoading}>再次登录</button>
              </div>
            ` : html`
              <div class="actions-row">
                ${pending ? html`
                  <button type="button" class="btn btn-outline" onClick=${onCancelLogin} disabled=${login.phase === 'starting'}>
                    <${Icon} name="X" size=${15} />取消登录
                  </button>
                ` : html`
                  <button type="button" class="btn btn-primary" onClick=${onStartLogin}>
                    <${Icon} name="QrCode" size=${16} />${login.phase === 'idle' ? '生成二维码' : '重新生成二维码'}
                  </button>
                `}
              </div>
            `}

            <p class="qr-hint">二维码有效期约 4 分钟；扫码后等待手机确认。登录进度会自动轮询，确认后账号由 wx-dump 写入本机 account.json，不会上传到第三方。</p>
          </div>
        </section>
      </div>
    `;
  }

  function QuickExportCard({ toast, handleAuthError, onFinished }) {
    const [form, setForm] = useState({ appid: '', username: '', version_type: '0', version: '', all_packages: false, beautify: false, unpack: true, out_dir: '' });
    const [job, setJob] = useState(null);
    const gen = useRef(0);
    const timer = useRef(null);
    const clearTimer = () => { if (timer.current) { clearTimeout(timer.current); timer.current = null; } };
    useEffect(() => () => { clearTimer(); gen.current += 1; }, []);
    const payload = res => (res && res.result && typeof res.result === 'object') ? res.result : null;
    const poll = async (id, g) => {
      if (g !== gen.current) return;
      try {
        const res = await api('export_status', { action: 'status', task_id: id });
        if (g !== gen.current) return;
        const state = res.state || '';
        setJob(prev => prev && prev.taskId === id ? {
          ...prev, state, phase: res.phase || '', result: payload(res) || prev.result,
          error: state === 'failed' ? (res.error || res.reason || '导出失败') : '',
        } : prev);
        if (['queued', 'running', 'pending'].includes(state)) {
          clearTimer(); timer.current = setTimeout(() => poll(id, g), 1200);
        } else if (state === 'done') {
          toast('导出完成'); if (onFinished) await onFinished();
        } else if (state === 'failed') {
          toast(res.error || res.reason || '导出失败', 'error');
        }
      } catch (err) {
        if (g !== gen.current) return;
        if (handleAuthError(err)) return;
        setJob(prev => prev ? { ...prev, state: 'failed', error: err.message } : prev);
        toast(err.message, 'error');
      }
    };
    const start = async () => {
      const appid = form.appid.trim();
      const username = form.username.trim();
      if (!appid && !username) { toast('请填写 AppID 或原始 ID（gh_）', 'error'); return; }
      clearTimer();
      const g = ++gen.current;
      setJob({ taskId: '', state: 'submitting', phase: '提交导出任务', result: null, error: '' });
      try {
        const args = { version_type: Number(form.version_type) || 0, all_packages: !!form.all_packages, beautify: !!form.beautify, unpack: !!form.unpack };
        if (appid) args.appid = appid;
        if (username) args.username = username;
        if (form.version.trim()) args.version = form.version.trim();
        if (form.out_dir.trim()) args.out_dir = form.out_dir.trim();
        const res = await api('export_mini_program', args);
        if (g !== gen.current) return;
        const id = res.task_id || '';
        const state = res.state || (res.ok ? 'queued' : 'failed');
        setJob({ taskId: id, state, phase: res.phase || '', result: payload(res), error: state === 'failed' ? (res.reason || res.error || '导出失败') : '' });
        if (id && ['queued', 'running'].includes(state)) { clearTimer(); timer.current = setTimeout(() => poll(id, g), 1200); }
        else if (state === 'done') { toast('导出完成'); if (onFinished) await onFinished(); }
      } catch (err) {
        if (g !== gen.current) return;
        if (handleAuthError(err)) return;
        setJob({ taskId: '', state: 'failed', phase: '', result: null, error: err.message });
        toast(err.message, 'error');
      }
    };
    const busy = !!(job && ['submitting', 'queued', 'running', 'pending'].includes(job.state));
    const lines = job ? jobResultLines(job.result) : [];
    return html`
      <section class="card">
        <div class="card-head">
          <div>
            <div class="card-title"><${Icon} name="Download" size=${18} />导出小程序包（任意 AppID）</div>
            <div class="card-sub">无需先在本机打开小程序，直接按 AppID 或原始 ID（gh_）从远程下载完整包。需已登录账号。</div>
          </div>
        </div>
        <div class="detail-action">
          <div class="form-grid">
            <label class="field"><span class="label">AppID（wx…）</span>
              <input class="input mono" value=${form.appid} disabled=${busy} placeholder="wx 开头的 18 位 AppID"
                onInput=${e => setForm(prev => ({ ...prev, appid: e.target.value }))} /></label>
            <label class="field"><span class="label">原始 ID（gh_…）</span>
              <input class="input mono" value=${form.username} disabled=${busy} placeholder="与 AppID 二选一"
                onInput=${e => setForm(prev => ({ ...prev, username: e.target.value }))} /></label>
            <div class="field"><span class="label">版本类型</span>
              <${Dropdown} value=${form.version_type} disabled=${busy} ariaLabel="版本类型"
                options=${[{ value: '0', label: '正式版' }, { value: '1', label: '体验版' }, { value: '2', label: '开发版' }, { value: '999', label: '预览版' }]}
                onChange=${value => setForm(prev => ({ ...prev, version_type: value }))} /></div>
            <label class="field"><span class="label">版本号（可选）</span>
              <input class="input" value=${form.version} disabled=${busy} placeholder="留空取最新"
                onInput=${e => setForm(prev => ({ ...prev, version: e.target.value }))} /></label>
            <label class="field span-2"><span class="label">输出目录（可选）</span>
              <input class="input mono" value=${form.out_dir} disabled=${busy} placeholder="留空使用默认导出目录（work/wxapkg-export）"
                onInput=${e => setForm(prev => ({ ...prev, out_dir: e.target.value }))} /></label>
          </div>
          <div class="check-row">
            <label class="check"><input type="checkbox" checked=${form.unpack} disabled=${busy} onChange=${e => setForm(prev => ({ ...prev, unpack: e.target.checked }))} />解包为工程</label>
            <label class="check"><input type="checkbox" checked=${form.all_packages} disabled=${busy} onChange=${e => setForm(prev => ({ ...prev, all_packages: e.target.checked }))} />全部分包</label>
            <label class="check"><input type="checkbox" checked=${form.beautify} disabled=${busy} onChange=${e => setForm(prev => ({ ...prev, beautify: e.target.checked }))} />美化代码</label>
          </div>
          <div class="actions-row">
            <button type="button" class="btn btn-primary btn-sm" disabled=${busy} onClick=${start}>
              <${Icon} name=${busy ? 'LoaderCircle' : 'Download'} size=${15} className=${busy ? 'spin' : ''} />${busy ? '导出中…' : '导出此小程序包'}
            </button>
          </div>
        </div>
        ${job && html`
          <div class=${'job-panel ' + (job.state === 'failed' ? 'bad' : job.state === 'done' ? 'ok' : '')}>
            <div class="job-head"><strong>导出任务 · ${jobStateLabel(job.state)}</strong>${job.taskId && html`<span class="mono muted text-sm">${job.taskId}</span>`}</div>
            ${job.phase && html`<div class="job-phase">${job.phase}</div>`}
            ${job.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${job.error}</span></div>`}
            ${lines.length > 0 && html`<div class="job-result">${lines.map(([label, value]) => html`<div class="job-result-row"><span>${label}</span><strong class="mono">${value}</strong></div>`)}</div>`}
          </div>
        `}
      </section>
    `;
  }

  function CatalogPage({ state, sources, wechatAvailable, onSearch, onSourceChange, onKeywordChange, onBrowse, onRebuild, onOpenDetail, onReset, onDebug, searchOffset, onSearchPage, toast, handleAuthError, onFinished }) {
    const { stats, items, total, offset, keyword, source, mode, loading, summary, note, rebuilding } = state;
    const totalPages = Math.max(1, Math.ceil((total || 0) / PAGE_SIZE));
    const pageNo = Math.floor((offset || 0) / PAGE_SIZE) + 1;
    const searched = mode === 'search';
    const online = searched && source !== 'offline';
    const searchTotalPages = Math.max(1, Math.ceil((items || []).length / SEARCH_PAGE_SIZE));
    const searchPageNo = Math.floor((searchOffset || 0) / SEARCH_PAGE_SIZE) + 1;
    const visibleItems = searched ? (items || []).slice(searchOffset || 0, (searchOffset || 0) + SEARCH_PAGE_SIZE) : items;
    return html`
      <div class="page-head">
        <p>在本机已下载的小程序包、应用宝在线目录和微信搜索之间查找小程序，点击卡片查看版本、文件详情或执行导出与离线解密。</p>
        <div class="actions-row">
          <button type="button" class="btn btn-outline btn-sm" onClick=${onRebuild} disabled=${rebuilding}>
            <${Icon} name=${rebuilding ? 'LoaderCircle' : 'RotateCw'} size=${15} className=${rebuilding ? 'spin' : ''} />
            ${rebuilding ? '重建中…' : '重建本机索引'}
          </button>
        </div>
      </div>

      ${stats && html`
        <div class="stat-grid">
          <${StatCard} icon="Box" label="本机小程序" value=${String(stats.app_count || 0)} hint=${`${stats.named || 0} 个已命名 · ${stats.with_packages || 0} 个有包`} />
          <${StatCard} icon="Package" tone="blue" label="本机包文件" value=${String(stats.total_packages || 0)} hint=${`总大小 ${formatSize(stats.total_pkg_bytes)}`} />
          <${StatCard} icon="Sparkles" label="公共库 / 基础库" value=${`${stats.public_lib_count || 0} / ${stats.base_lib_count || 0}`} hint=${Array.isArray(stats.roots) && stats.roots.length ? `${stats.roots.length} 个扫描目录` : '来自账号运行目录'} />
          <${StatCard} icon="Clock" tone="amber" label="索引更新时间" value=${formatTime(stats.generated_at)} hint="重建后可发现新启动的小程序" />
        </div>
      `}

      <section class="card">
        <form class="toolbar" onSubmit=${e => { e.preventDefault(); onSearch(0); }}>
          <div class="search-box">
            <${Icon} name="Search" size=${17} />
            <input class="input" type="search" id="catalogKeyword" placeholder="输入小程序名称或 AppID" maxlength="100"
              value=${keyword} onInput=${e => onKeywordChange(e.target.value)} aria-label="搜索关键词" />
          </div>
          <${Dropdown} id="searchSource" className="source-dropdown" value=${source} options=${sources}
            ariaLabel="搜索来源" onChange=${onSourceChange} />
          <button type="submit" class="btn btn-primary" disabled=${loading}>
            <${Icon} name=${loading ? 'LoaderCircle' : 'Search'} size=${16} className=${loading ? 'spin' : ''} />搜索
          </button>
          ${(keyword || mode === 'search') && html`
            <button type="button" class="btn btn-ghost" onClick=${onReset}>清空</button>
          `}
        </form>
      </section>

      <section class="card">
        <div class="card-head">
          <div>
            <div class="card-title"><${Icon} name=${searched ? 'Sparkles' : 'Layers'} size=${18} />${searched ? '搜索结果' : '本机小程序'}</div>
            <div class="card-sub">${summary || '正在加载本机索引…'}</div>
          </div>
          ${note && html`<span class="badge badge-muted">${note}</span>`}
        </div>
        ${loading ? html`
          <div class="result-grid">
            ${[1, 2, 3, 4, 5, 6].map(i => html`<div key=${i} class="skeleton sk-96"></div>`)}
          </div>
        ` : items.length ? html`
          <div class="result-grid">
            ${visibleItems.map(app => {
              const origin = { directory: '补充目录', offline: '离线', yyb: '应用宝', wechat: '微信搜索' }[app.source];
              const badgeText = online ? (origin || (app.kind === 'mini_game' ? '小游戏' : '小程序')) : `${app.package_count || 0} 个包`;
              return html`
                <div key=${app.appid} class="app-card" role="button" tabindex="0"
                  onClick=${() => onOpenDetail(app, online)}
                  onKeyDown=${e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); onOpenDetail(app, online); } }}>
                  <div class="app-card-top">
                    <span class="tile">${String(app.name || '小').slice(0, 1)}</span>
                    <span class="app-card-title">
                      <span class="app-name" title=${app.name || ''}>${app.name || '未命名小程序'}</span>
                      <span class="app-id">${app.appid}</span>
                    </span>
                  </div>
                  <div class="app-card-foot">
                    <span>${online ? (app.kind === 'mini_game' ? '小游戏' : app.kind === 'mini_program' ? '小程序' : '来自在线目录') : `最后使用 ${formatTime(app.last_used)}`}</span>
                    <span class="app-card-actions">
                      <span class="badge badge-muted">${badgeText}</span>
                      <button type="button" class="btn btn-outline btn-sm" title="打开该小程序并进入运行时调试"
                        onClick=${e => { e.stopPropagation(); onDebug(app); }}>
                        <${Icon} name="Play" size=${13} />调试
                      </button>
                    </span>
                  </div>
                </div>
              `;
            })}
          </div>
          ${!searched && total > PAGE_SIZE && html`
            <div class="pager mt-4">
              <button type="button" class="btn btn-outline btn-sm" disabled=${offset <= 0 || loading} onClick=${() => onBrowse(Math.max(0, offset - PAGE_SIZE))}>上一页</button>
              <span class="muted text-sm">第 ${pageNo} / ${totalPages} 页 · 共 ${total} 个</span>
              <button type="button" class="btn btn-outline btn-sm" disabled=${offset + PAGE_SIZE >= total || loading} onClick=${() => onBrowse(offset + PAGE_SIZE)}>下一页</button>
            </div>
          `}
          ${searched && items.length > SEARCH_PAGE_SIZE && html`
            <div class="pager mt-4">
              <button type="button" class="btn btn-outline btn-sm" disabled=${(searchOffset || 0) <= 0 || loading} onClick=${() => onSearchPage(Math.max(0, (searchOffset || 0) - SEARCH_PAGE_SIZE))}>上一页</button>
              <span class="muted text-sm">第 ${searchPageNo} / ${searchTotalPages} 页 · 共 ${items.length} 条</span>
              <button type="button" class="btn btn-outline btn-sm" disabled=${(searchOffset || 0) + SEARCH_PAGE_SIZE >= items.length || loading} onClick=${() => onSearchPage((searchOffset || 0) + SEARCH_PAGE_SIZE)}>下一页</button>
            </div>
          `}
        ` : html`
          <div class="empty">
            <${Icon} name="FolderOpen" size=${22} />
            <span>${searched ? '没有找到匹配的小程序，换个关键词或来源试试。' : '本机索引暂无数据，启动过小程序后可点击「重建本机索引」。'}</span>
          </div>
        `}
      </section>

      <${QuickExportCard} toast=${toast} handleAuthError=${handleAuthError} onFinished=${onFinished} />
    `;
  }

  function ToolRunner({ tool, toast, handleAuthError, onFinished }) {
    const [args, setArgs] = useState('{}');
    const [out, setOut] = useState(null);
    const run = async () => {
      let parsed;
      const text = args.trim();
      if (!text) parsed = {};
      else {
        try { parsed = JSON.parse(text); } catch (e) { setOut({ error: '参数不是合法 JSON：' + e.message }); return; }
        if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
          setOut({ error: '参数必须是 JSON 对象，例如 {"appid":"wx..."}' });
          return;
        }
      }
      setOut({ loading: true });
      try {
        const data = await api(tool.name, parsed);
        setOut({ data });
        toast('已执行 ' + tool.name);
        if (onFinished) await onFinished();
      } catch (err) {
        if (handleAuthError(err)) return;
        setOut({ error: err.message });
        toast(err.message, 'error');
      }
    };
    return html`
      <div class="tool-runner">
        <div class="card-head">
          <div>
            <div class="card-title"><${Icon} name="PlayCircle" size=${16} />直接执行</div>
            <div class="card-sub">填写 JSON 参数后直接调用该工具；上方开关只控制 MCP 客户端可见性，不影响这里的执行。</div>
          </div>
        </div>
        <textarea class="code-area" rows="4" value=${args} spellcheck="false"
          aria-label=${tool.name + ' 参数 JSON'} onInput=${e => setArgs(e.target.value)}></textarea>
        <div class="actions-row">
          <button type="button" class="btn btn-primary btn-sm" disabled=${!!(out && out.loading)} onClick=${run}>
            <${Icon} name=${out && out.loading ? 'LoaderCircle' : 'Play'} size=${15} className=${out && out.loading ? 'spin' : ''} />
            ${out && out.loading ? '正在执行…' : '执行'}
          </button>
          <button type="button" class="btn btn-ghost btn-sm" onClick=${() => { setArgs('{}'); setOut(null); }}>重置参数</button>
        </div>
        <${ToolResult} out=${out} />
      </div>
    `;
  }

  function ToolsPage({ overview, toolsFilter, setToolsFilter, toolGroup, setToolGroup, expanded, toggleExpanded, savingSettings, onToggleTool, onBulkTools, mcpEnabled, onToggleMCP, toast, handleAuthError, onFinished }) {
    const tools = useMemo(() => ((overview && overview.tools) || []).map(tool => ({ ...tool, group: classifyTool(tool) })), [overview]);
    const counts = useMemo(() => {
      const map = { all: tools.length };
      for (const group of TOOL_GROUPS) {
        if (group.id !== 'all') map[group.id] = tools.filter(t => t.group.id === group.id).length;
      }
      map.other = tools.filter(t => t.group.id === 'other').length;
      return map;
    }, [tools]);
    const groupOptions = TOOL_GROUPS.concat([{ id: 'other', label: '其他' }]).filter(g => g.id === 'all' || counts[g.id] > 0);
    const query = toolsFilter.trim().toLowerCase();
    const visible = tools.filter(tool => {
      if (toolGroup !== 'all' && tool.group.id !== toolGroup) return false;
      return !query || (tool.name + ' ' + tool.description).toLowerCase().includes(query);
    });
    const enabled = tools.filter(t => t.enabled).length;
    return html`
      <div class="page-head">
        <p>开关控制 Agent 能发现和调用的工具，不影响在工作台中的操作。点击工具名称可展开参数结构。</p>
        <div class="actions-row">
          <span class="badge badge-muted">${enabled} / ${tools.length} 已启用</span>
          <button type="button" class="btn btn-outline btn-sm" disabled=${savingSettings} onClick=${() => onBulkTools(true)}>
            <${Icon} name="CheckCheck" size=${15} />全部启用
          </button>
          <button type="button" class="btn btn-outline btn-sm" disabled=${savingSettings} onClick=${() => onBulkTools(false)}>
            <${Icon} name="CircleX" size=${15} />全部停用
          </button>
          <label class="check" title="关闭后所有 MCP 客户端都看不到任何工具；Web 工作台不受影响，可随时重新开启（真实调用 mcp-enabled 接口并持久化）">
            <input type="checkbox" checked=${!!mcpEnabled} disabled=${savingSettings} onChange=${e => onToggleMCP(e.target.checked)} />允许 MCP 调用（总开关）
          </label>
        </div>
      </div>
      <div class="alert info">
        <${Icon} name="Info" size=${17} />
        <span>默认启动会加载账号、目录、导出、离线解密以及运行时、调试与动态分析工具；无 DISPLAY 时会尝试自动启动 Xvfb 虚拟显示（-xvfb=false 可关闭）。工程扫描和 NetLog 工具需要指定目录：用 -project 指定项目目录、-netlog-dir 指定 NetLog 目录追加。传 -host "" 可关闭运行时工具，传 -debug=false 可关闭调试与动态分析工具。</span>
      </div>

      <section class="card">
        <div class="toolbar mb-3">
          <div class="search-box">
            <${Icon} name="Search" size=${17} />
            <input class="input" type="search" placeholder="按名称或用途筛选工具" value=${toolsFilter}
              onInput=${e => setToolsFilter(e.target.value)} aria-label="筛选工具" />
          </div>
        </div>
        <div class="segmented mb-2" role="tablist" aria-label="工具分组">
          ${groupOptions.map(group => html`
            <button key=${group.id} type="button" class=${'seg-btn' + (toolGroup === group.id ? ' active' : '')}
              onClick=${() => setToolGroup(group.id)} aria-pressed=${toolGroup === group.id}>
              ${group.label}<span class="seg-count">${counts[group.id] || 0}</span>
            </button>
          `)}
        </div>
        <div class="bulk-row">
          <span class="muted text-sm">当前筛选结果 ${visible.length} 个工具</span>
          <div class="actions-row">
            <button type="button" class="btn btn-outline btn-sm" disabled=${savingSettings || !visible.length}
              onClick=${() => onBulkTools(true, visible.map(tool => tool.name))}>
              <${Icon} name="Check" size=${14} />启用筛选结果
            </button>
            <button type="button" class="btn btn-outline btn-sm" disabled=${savingSettings || !visible.length}
              onClick=${() => onBulkTools(false, visible.map(tool => tool.name))}>
              <${Icon} name="Minus" size=${14} />停用筛选结果
            </button>
          </div>
        </div>
        ${!overview ? html`
          <div class="skeleton sk-160"></div>
        ` : visible.length ? html`
          <div>
            ${visible.map(tool => {
              const open = !!expanded[tool.name];
              return html`
                <div key=${tool.name} class=${'tool-row' + (open ? ' expanded' : '')}>
                  <div class="tool-main-row">
                    <button type="button" class="tool-info" onClick=${() => toggleExpanded(tool.name)} aria-expanded=${open}>
                      <span class="tool-glyph"><${Icon} name=${tool.group.id === 'account' ? 'KeyRound' : tool.group.id === 'catalog' ? 'Search' : tool.group.id === 'runtime' ? 'Terminal' : tool.group.id === 'dynamic' ? 'Activity' : tool.group.id === 'package' ? 'Package' : 'Wrench'} size=${17} /></span>
                      <span class="tool-text">
                        <span class="tool-name">
                          <span>${tool.name}</span>
                          <span class="badge badge-muted">${tool.group.label}</span>
                        </span>
                        <span class="tool-desc">
                          <span class="tool-desc-html" dangerouslySetInnerHTML=${{ __html: descriptionHTML(tool.description) }}></span>
                        </span>
                      </span>
                    </button>
                    <div class="tool-side">
                      <button type="button" class="switch" role="switch" aria-checked=${tool.enabled ? 'true' : 'false'}
                        aria-label=${'启用或停用 ' + tool.name} disabled=${savingSettings}
                        onClick=${() => onToggleTool(tool)}></button>
                    </div>
                  </div>
                  ${open && html`
                    <div class="tool-schema">
                      <pre>${JSON.stringify(tool.schema, null, 2)}</pre>
                    </div>
                    <${ToolRunner} tool=${tool} toast=${toast} handleAuthError=${handleAuthError} onFinished=${onFinished} />
                  `}
                </div>
              `;
            })}
          </div>
        ` : html`
          <div class="empty"><${Icon} name="Search" size=${20} /><span>没有匹配的工具，试试其他筛选条件。</span></div>
        `}
      </section>
    `;
  }

  function LogsPage({ overview, filter, setFilter, onExport, onClear }) {
    const logs = ((overview && overview.log) || []).slice().reverse();
    const stats = { ok: 0, error: 0, cached: 0 };
    for (const item of logs) stats[item.result] = (stats[item.result] || 0) + 1;
    const visible = filter === 'all' ? logs : logs.filter(item => item.result === filter);
    return html`
      <div class="page-head">
        <p>记录账号、登录服务、搜索、导出、解密、工具开关等运行事件；不记录二维码、访问密钥和登录凭据，独立 stdio 进程日志不在这里。</p>
        <div class="actions-row">
          <button type="button" class="btn btn-outline btn-sm" onClick=${onExport}>
            <${Icon} name="Download" size=${15} />导出诊断 JSON
          </button>
          <button type="button" class="btn btn-outline btn-sm" onClick=${onClear} disabled=${!logs.length}>
            <${Icon} name="Trash2" size=${15} />清空日志
          </button>
        </div>
      </div>

      <section class="card">
        <div class="card-head log-head">
          <div class="log-summary">
            <span class="badge badge-muted">全部 ${logs.length}</span>
            <span class="badge badge-ok">成功 ${stats.ok || 0}</span>
            <span class="badge badge-bad">失败 ${stats.error || 0}</span>
            <span class="badge badge-info">缓存 ${stats.cached || 0}</span>
          </div>
          <div class="segmented" role="tablist" aria-label="日志筛选">
            ${[{ id: 'all', label: '全部' }, { id: 'ok', label: '成功' }, { id: 'error', label: '失败' }, { id: 'cached', label: '缓存' }].map(opt => html`
              <button key=${opt.id} type="button" class=${'seg-btn' + (filter === opt.id ? ' active' : '')}
                onClick=${() => setFilter(opt.id)} aria-pressed=${filter === opt.id}>${opt.label}</button>
            `)}
          </div>
        </div>
        ${visible.length ? html`
          <div class="log-stream" role="log" aria-label="运行日志">
            ${visible.map((item, index) => html`
              <div key=${index} class=${'log-line ' + (item.result || 'ok')}>
                <span class="log-time">${formatClock(item.time)}</span>
                <span class=${'log-level ' + (item.result || 'ok')}>${LOG_RESULT[item.result] || item.result || '信息'}</span>
                <span class="log-message">${logText(item)}</span>
                <span class="log-meta">${item.source || 'GUI'}${item.tool ? ' · ' + item.tool : ''}${item.ms ? ' · ' + formatMs(item.ms) : ''}</span>
              </div>
            `)}
          </div>
        ` : html`
          <div class="empty"><${Icon} name="ScrollText" size=${22} /><span>${logs.length ? '当前筛选条件下没有日志。' : '暂无运行日志。'}</span></div>
        `}
      </section>
    `;
  }

  function AboutPage({ themePref, setThemePref, onExport, onExportZip, zipBusy, onRefresh }) {
    return html`
      <div class="page-head">
        <p>开发者、版本、外观与诊断信息。</p>
        <div class="actions-row">
          <button type="button" class="btn btn-outline btn-sm" onClick=${onRefresh}>
            <${Icon} name="RefreshCw" size=${15} />刷新
          </button>
        </div>
      </div>

      <section class="card">
        <div class="about-head">
          <img class="about-icon" src="/app_icon.jpg" alt="荧惑安全" width="72" height="72" />
          <div class="about-info">
            <div class="about-title-row">
              <h2>小程序工作台</h2>
              <span class="badge badge-muted">WMPF / MCP · Linux</span>
            </div>
            <p class="about-meta">开发者　Huo</p>
            <p class="about-meta">公众号　荧惑安全</p>
            <p class="about-meta">账号登录、目录与搜索、包导出与离线解密的一体化 Linux 工作台。</p>
            <p class="about-meta">开源仓库：<a class="repo-link" href="https://github.com/yiyihuohuo/WMPFWorkbench-go" target="_blank" rel="noopener noreferrer">github.com/yiyihuohuo/WMPFWorkbench-go</a></p>
          </div>
        </div>
      </section>

      <div class="grid-2">
        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Palette" size=${18} />外观</div>
              <div class="card-sub">跟随系统时按浏览器/系统的深色或浅色偏好自动切换。</div>
            </div>
          </div>
          <div class="theme-choices" role="group" aria-label="外观主题">
            ${THEME_OPTIONS.map(option => html`
              <button key=${option.id} type="button" class=${'theme-btn' + (themePref === option.id ? ' active' : '')}
                onClick=${() => setThemePref(option.id)} aria-pressed=${themePref === option.id}>${option.label}</button>
            `)}
          </div>
        </section>
        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="FileDown" size=${18} />诊断日志</div>
              <div class="card-sub">导出工具开关与运行日志（JSON），或由后端打包脱敏的配置/环境/服务/工具状态为 ZIP。</div>
            </div>
          </div>
          <div class="actions-row">
            <button type="button" class="btn btn-outline btn-sm" onClick=${onExport}>
              <${Icon} name="Download" size=${15} />导出诊断 JSON
            </button>
            <button type="button" class="btn btn-primary btn-sm" onClick=${onExportZip} disabled=${zipBusy}>
              <${Icon} name=${zipBusy ? 'LoaderCircle' : 'FileArchive'} size=${15} className=${zipBusy ? 'spin' : ''} />${zipBusy ? '打包中…' : '导出诊断 ZIP'}
            </button>
          </div>
          <p class="qr-hint mt-3">ZIP 由工作台后端真实生成，包含环境、端口配置、进程状态、工具开关与运行日志；访问密钥、MCP/CDP token 与登录凭据均已脱敏，不含二维码，可安全用于反馈分析。</p>
        </section>
      </div>

      <section class="card">
        <div class="card-head">
          <div>
            <div class="card-title"><${Icon} name="Scale" size=${18} />免责声明</div>
          </div>
        </div>
        <p class="about-note disclaimer">1. 本软件仅供个人学习、研究与安全技术交流使用，不得用于商业用途或任何非法目的。
2. 使用本软件分析的小程序、应用与数据，须为本人所有或已获得权利人明确授权；未经授权不得抓取、复制、存储或传播他人数据与个人信息。
3. 使用者应自行遵守《中华人民共和国网络安全法》《数据安全法》《个人信息保护法》等法律法规以及微信、腾讯的服务条款。因违规或不当使用产生的一切后果由使用者自行承担，开发者不承担任何直接或间接责任。
4. 本软件按“现状”提供，不附带任何明示或暗示的担保；使用前请自行评估风险并做好数据备份。</p>
      </section>
    `;
  }

  function jobStateLabel(state) {
    return {
      submitting: '提交中…', queued: '排队中', running: '进行中', pending: '等待中',
      done: '已完成', failed: '失败', cancelled: '已取消', unknown: '任务不存在',
    }[state] || state || '等待中';
  }

  function jobResultLines(result) {
    if (!result || typeof result !== 'object') return [];
    const lines = [];
    const out = result.out_dir || result.outDir;
    if (out) lines.push(['输出目录', String(out)]);
    if (result.unpacked_dir) lines.push(['还原工程', String(result.unpacked_dir)]);
    if (result.restored_files != null) lines.push(['还原文件', String(result.restored_files) + ' 个']);
    if (Array.isArray(result.packages)) lines.push(['包文件', result.packages.length + ' 个']);
    else if (typeof result.packages === 'number') lines.push(['包文件', result.packages + ' 个']);
    if (result.decrypted_packages != null) lines.push(['已解密', String(result.decrypted_packages) + ' 个']);
    if (result.total_bytes) lines.push(['总大小', formatSize(result.total_bytes)]);
    return lines;
  }

  function DetailModal({ detail, onClose, toast, handleAuthError, onFinished, onDebug }) {
    const app = detail.app || {};
    const appid = app.appid || '';
    const [exportOpts, setExportOpts] = useState({ version_type: '0', version: '', all_packages: false, unpack: true, beautify: false, out_dir: '' });
    const [decryptOpts, setDecryptOpts] = useState({ restore: true, pretty: false });
    const [job, setJob] = useState(null);
    const [surface, setSurface] = useState({ loading: false, data: null, error: '' });
    const jobGen = useRef(0);
    const timerRef = useRef(null);

    const clearTimer = () => {
      if (timerRef.current) { clearTimeout(timerRef.current); timerRef.current = null; }
    };

    useEffect(() => () => { clearTimer(); jobGen.current += 1; }, []);
    useEffect(() => {
      clearTimer();
      jobGen.current += 1;
      setJob(null);
      setSurface({ loading: false, data: null, error: '' });
    }, [appid]);

    const jobBusy = !!(job && (job.loading || ['submitting', 'queued', 'running', 'pending'].includes(job.state)));
    const jobPayload = res => {
      if (res && res.result && typeof res.result === 'object') return res.result;
      return res && typeof res === 'object' ? res : null;
    };

    const pollJob = async (kind, id, gen) => {
      if (gen !== jobGen.current) return;
      try {
        const res = kind === 'export'
          ? await api('export_status', { action: 'status', task_id: id })
          : await api('decrypt_wxapkg', { action: 'status', task_id: id });
        if (gen !== jobGen.current) return;
        const state = res.state || '';
        setJob(prev => prev && prev.taskId === id ? {
          ...prev, loading: false, state: state || prev.state, phase: res.phase || '',
          elapsedMs: res.elapsed_ms ?? prev.elapsedMs, result: jobPayload(res) || prev.result,
          error: state === 'failed' ? (res.error || res.reason || (kind === 'export' ? '导出失败' : '解密失败')) : '',
        } : prev);
        if (['queued', 'running', 'pending'].includes(state)) {
          clearTimer();
          timerRef.current = setTimeout(() => pollJob(kind, id, gen), 1200);
        } else if (state === 'done') {
          toast(kind === 'export' ? '导出完成' : '离线解密完成');
          await onFinished();
        } else if (state === 'failed') {
          toast(res.error || res.reason || (kind === 'export' ? '导出失败' : '解密失败'), 'error');
        }
      } catch (err) {
        if (gen !== jobGen.current) return;
        if (handleAuthError(err)) { onClose(); return; }
        setJob(prev => prev ? { ...prev, loading: false, state: 'failed', error: err.message } : prev);
        toast(err.message, 'error');
      }
    };

    const scheduleJob = (kind, id, gen) => {
      clearTimer();
      timerRef.current = setTimeout(() => pollJob(kind, id, gen), 1200);
    };

    const startExport = async () => {
      if (jobBusy) return;
      clearTimer();
      const gen = ++jobGen.current;
      const opts = exportOpts;
      setJob({ kind: 'export', loading: true, taskId: '', state: 'submitting', phase: '提交导出任务', elapsedMs: 0, result: null, error: '' });
      try {
        const args = { appid, version_type: Number(opts.version_type) || 0, unpack: !!opts.unpack, all_packages: !!opts.all_packages, beautify: !!opts.beautify };
        if (opts.version.trim()) args.version = opts.version.trim();
        if (opts.out_dir.trim()) args.out_dir = opts.out_dir.trim();
        const res = await api('export_mini_program', args);
        if (gen !== jobGen.current) return;
        const id = res.task_id || '';
        const state = res.state || (res.ok ? 'queued' : 'failed');
        setJob({ kind: 'export', loading: false, taskId: id, state, phase: res.phase || '', elapsedMs: 0, result: jobPayload(res), error: state === 'failed' ? (res.reason || res.error || '导出失败') : '' });
        if (id && ['queued', 'running'].includes(state)) scheduleJob('export', id, gen);
        else if (state === 'done') { toast('导出完成'); await onFinished(); }
      } catch (err) {
        if (gen !== jobGen.current) return;
        if (handleAuthError(err)) { onClose(); return; }
        setJob({ kind: 'export', loading: false, taskId: '', state: 'failed', phase: '', elapsedMs: 0, result: null, error: err.message });
        toast(err.message, 'error');
      }
    };

    const startDecrypt = async () => {
      if (jobBusy) return;
      clearTimer();
      const gen = ++jobGen.current;
      setJob({ kind: 'decrypt', loading: true, taskId: '', state: 'submitting', phase: '提交离线解密任务', elapsedMs: 0, result: null, error: '' });
      try {
        const res = await api('decrypt_wxapkg', { action: 'start', appid, restore: !!decryptOpts.restore, pretty: !!decryptOpts.pretty });
        if (gen !== jobGen.current) return;
        const id = res.task_id || '';
        const state = res.state || (res.ok ? 'queued' : 'failed');
        setJob({ kind: 'decrypt', loading: false, taskId: id, state, phase: res.phase || '', elapsedMs: res.elapsed_ms || 0, result: jobPayload(res), error: state === 'failed' ? (res.reason || res.error || '解密失败') : '' });
        if (id && ['queued', 'running'].includes(state)) scheduleJob('decrypt', id, gen);
        else if (state === 'done') { toast('离线解密完成'); await onFinished(); }
      } catch (err) {
        if (gen !== jobGen.current) return;
        if (handleAuthError(err)) { onClose(); return; }
        setJob({ kind: 'decrypt', loading: false, taskId: '', state: 'failed', phase: '', elapsedMs: 0, result: null, error: err.message });
        toast(err.message, 'error');
      }
    };

    const cancelJob = async () => {
      if (!job || !job.taskId) return;
      clearTimer();
      jobGen.current += 1;
      try {
        if (job.kind === 'export') await api('export_status', { action: 'cancel', task_id: job.taskId });
        else await api('decrypt_wxapkg', { action: 'cancel', task_id: job.taskId });
        setJob(prev => prev ? { ...prev, loading: false, state: 'cancelled', phase: '' } : prev);
        toast('已取消任务');
        await onFinished();
      } catch (err) {
        if (handleAuthError(err)) { onClose(); return; }
        toast(err.message, 'error');
      }
    };

    const runSurface = async () => {
      setSurface({ loading: true, data: null, error: '' });
      try {
        const data = await api('extract_api_surface', { appid, limit: 100, include_page_map: false });
        setSurface({ loading: false, data, error: '' });
        toast('已完成静态接口面提取');
        await onFinished();
      } catch (err) {
        if (handleAuthError(err)) { onClose(); return; }
        setSurface({ loading: false, data: null, error: err.message });
      }
    };

    const data = detail.data || {};
    const indexed = data.indexed || data;
    const gameType = data.game_type || data.gameType || indexed.game_type || app.game_type;
    const typeText = { 1: '小程序', 2: '小游戏', 3: '小程序' }[gameType] || (detail.online ? '在线目录' : '未分类');
    const versions = Array.isArray(data.versions) ? data.versions.join('、') : (data.version ? String(data.version) : '—');
    const pkgBytes = data.package_bytes ?? data.total_bytes ?? indexed.pkg_bytes;
    const lastUsed = data.last_used || indexed.last_used;
    const pkgList = (data.packages || data.files || indexed.packages || []);
    const jobLines = job ? jobResultLines(job.result) : [];

    return html`
      <${Modal} title=${detail.title} wide onClose=${onClose}>
        ${detail.loading ? html`
          <div class="stack">
            <div class="skeleton sk-24"></div>
            <div class="skeleton sk-180"></div>
          </div>
        ` : detail.error ? html`
          <div class="alert"><${Icon} name="CircleAlert" size=${17} /><span>${detail.error}</span></div>
        ` : html`
          <div class="detail-grid">
            <div class="detail-row"><span>AppID</span><strong class="mono">${appid}</strong></div>
            <div class="detail-row"><span>名称</span><strong>${data.name || data.app_name || indexed.name || app.name || '—'}</strong></div>
            <div class="detail-row"><span>类型</span><strong>${typeText}</strong></div>
            <div class="detail-row"><span>版本</span><strong>${versions}</strong></div>
            <div class="detail-row"><span>本机包数量</span><strong>${data.package_count ?? indexed.package_count ?? '—'}</strong></div>
            <div class="detail-row"><span>总大小</span><strong>${formatSize(pkgBytes)}</strong></div>
            <div class="detail-row"><span>最后使用</span><strong>${formatTime(lastUsed)}</strong></div>
            ${detail.online && html`
              <div class="detail-row"><span>上架状态</span><strong>${data.listing_state || '未知'}</strong></div>
              ${data.listing_reason && html`<div class="detail-row"><span>说明</span><strong>${data.listing_reason}</strong></div>`}
            `}
          </div>
          ${onDebug && html`
            <div class="actions-row">
              <button type="button" class="btn btn-primary btn-sm" onClick=${() => { onClose(); onDebug(app); }}>
                <${Icon} name="Play" size=${15} />打开并调试
              </button>
              <span class="muted text-sm">使用当前账号启动该小程序，并跳转到运行时与调试页面。</span>
            </div>
          `}
          ${pkgList.length ? html`
            <div>
              <div class="label mb-1">包文件 (${pkgList.length})</div>
              <div class="pkg-list">
                ${pkgList.map((pkg, index) => html`
                  <div key=${index} class="pkg-item"><span>${pkg.file || pkg.path || pkg.name || '-'}</span><span class="nowrap">${formatSize(pkg.bytes ?? pkg.size)}</span></div>
                `)}
              </div>
            </div>
          ` : null}

          <div class=${'detail-action' + (jobBusy ? ' busy' : '')}>
            <div class="detail-action-title"><${Icon} name="Download" size=${17} />导出小程序包</div>
            <p class="detail-action-sub">通过 wx-dump 下载该 AppID 的完整包，可指定版本类型、版本号与解包选项。</p>
            <div class="form-grid">
              <div class="field"><span class="label">版本类型</span>
                <${Dropdown} value=${exportOpts.version_type} disabled=${jobBusy} ariaLabel="版本类型"
                  options=${[{ value: '0', label: '正式版' }, { value: '1', label: '体验版' }, { value: '2', label: '开发版' }, { value: '999', label: '预览版' }]}
                  onChange=${value => setExportOpts(prev => ({ ...prev, version_type: value }))} />
              </div>
              <label class="field"><span class="label">版本号（可选）</span>
                <input class="input" value=${exportOpts.version} disabled=${jobBusy} placeholder="留空取最新"
                  onInput=${e => setExportOpts(prev => ({ ...prev, version: e.target.value }))} />
              </label>
            </div>
            <label class="field"><span class="label">输出目录（可选）</span>
              <input class="input" value=${exportOpts.out_dir} disabled=${jobBusy} placeholder="留空使用默认导出目录（work/wxapkg-export）"
                onInput=${e => setExportOpts(prev => ({ ...prev, out_dir: e.target.value }))} />
            </label>
            <div class="check-row">
              <label class="check"><input type="checkbox" checked=${exportOpts.unpack} disabled=${jobBusy}
                onChange=${e => setExportOpts(prev => ({ ...prev, unpack: e.target.checked }))} />解包为工程</label>
              <label class="check"><input type="checkbox" checked=${exportOpts.all_packages} disabled=${jobBusy}
                onChange=${e => setExportOpts(prev => ({ ...prev, all_packages: e.target.checked }))} />全部分包</label>
              <label class="check"><input type="checkbox" checked=${exportOpts.beautify} disabled=${jobBusy}
                onChange=${e => setExportOpts(prev => ({ ...prev, beautify: e.target.checked }))} />美化代码</label>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-primary btn-sm" onClick=${startExport} disabled=${jobBusy}>
                <${Icon} name=${jobBusy && job.kind === 'export' ? 'LoaderCircle' : 'Download'} size=${15} className=${jobBusy && job.kind === 'export' ? 'spin' : ''} />开始导出
              </button>
            </div>
          </div>

          <div class="detail-action">
            <div class="detail-action-title"><${Icon} name="FileArchive" size=${17} />离线解密与静态接口面</div>
            <p class="detail-action-sub">需要本机已有该小程序的下载包；解密后还原工程目录，并可提取请求地址、云函数与页面信息。</p>
            <div class="check-row">
              <label class="check"><input type="checkbox" checked=${decryptOpts.restore} disabled=${jobBusy}
                onChange=${e => setDecryptOpts(prev => ({ ...prev, restore: e.target.checked }))} />还原工程</label>
              <label class="check"><input type="checkbox" checked=${decryptOpts.pretty} disabled=${jobBusy}
                onChange=${e => setDecryptOpts(prev => ({ ...prev, pretty: e.target.checked }))} />格式化脚本</label>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-outline btn-sm" onClick=${startDecrypt} disabled=${jobBusy}>
                <${Icon} name=${jobBusy && job.kind === 'decrypt' ? 'LoaderCircle' : 'FileArchive'} size=${15} className=${jobBusy && job.kind === 'decrypt' ? 'spin' : ''} />离线解密
              </button>
              <button type="button" class="btn btn-outline btn-sm" onClick=${runSurface} disabled=${surface.loading}>
                <${Icon} name=${surface.loading ? 'LoaderCircle' : 'Braces'} size=${15} className=${surface.loading ? 'spin' : ''} />提取静态接口面
              </button>
            </div>
            ${surface.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${surface.error}</span></div>`}
            ${surface.data && html`
              <div class="surface-grid">
                <div class="surface-cell"><span>请求地址</span><b>${surface.data.request_urls_total ?? 0}</b></div>
                <div class="surface-cell"><span>域名</span><b>${surface.data.hosts_total ?? 0}</b></div>
                <div class="surface-cell"><span>微信 API</span><b>${surface.data.wx_api_urls_total ?? 0}</b></div>
                <div class="surface-cell"><span>云函数</span><b>${surface.data.cloud_functions_total ?? 0}</b></div>
                <div class="surface-cell"><span>页面</span><b>${surface.data.pages_total ?? 0}</b></div>
                <div class="surface-cell"><span>扫描文件</span><b>${surface.data.scanned_files ?? 0}</b></div>
              </div>
            `}
          </div>

          ${job && html`
            <div class=${'job-panel ' + (job.state === 'failed' ? 'bad' : job.state === 'done' ? 'ok' : '')}>
              <div class="job-head">
                <strong>${job.kind === 'export' ? '导出任务' : '离线解密'} · ${jobStateLabel(job.state)}</strong>
                ${job.taskId && html`<span class="mono muted text-sm">${job.taskId}</span>`}
                ${job.elapsedMs ? html`<span class="mono muted text-sm">${formatMs(job.elapsedMs)}</span>` : null}
                ${jobBusy && html`
                  <button type="button" class="btn btn-outline btn-sm" onClick=${cancelJob}>取消任务</button>
                `}
              </div>
              ${job.phase && html`<div class="job-phase">${job.phase}</div>`}
              ${job.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${job.error}</span></div>`}
              ${jobLines.length > 0 && html`
                <div class="job-result">
                  ${jobLines.map(([label, value]) => html`<div class="job-result-row"><span>${label}</span><strong class="mono">${value}</strong></div>`)}
                </div>
              `}
            </div>
          `}
        `}
      </${Modal}>
    `;
  }

  function prettyJSON(value) {
    try { return JSON.stringify(value, null, 2); } catch (e) { return String(value); }
  }

  function ToolResult({ out }) {
    if (!out) return null;
    if (out.loading) return html`<div class="tool-result loading"><span class="spinner"></span><span>正在执行…</span></div>`;
    if (out.error) return html`<div class="tool-result"><div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${out.error}</span></div></div>`;
    return html`<pre class="json-block">${prettyJSON(out.data)}</pre>`;
  }

  function PageTabs({ tabs, value, onChange }) {
    return html`
      <div class="page-tabs" role="tablist" aria-label="页内分页">
        ${tabs.map(tab => html`
          <button key=${tab.id} type="button" role="tab" aria-selected=${value === tab.id}
            class=${'page-tab' + (value === tab.id ? ' active' : '')}
            onClick=${() => onChange(tab.id)}>
            <${Icon} name=${tab.icon} size=${15} />
            <span>${tab.label}</span>
            ${tab.hint ? html`<span class="page-tab-hint">${tab.hint}</span>` : null}
          </button>
        `)}
      </div>
    `;
  }

  function runtimeHostLabel(value) {
    return { stopped: '未启动', starting: '启动中', running: '运行中', ready: '就绪', exited: '已退出', error: '异常' }[value] || value || '未知';
  }

  function cdpLabel(value) {
    return { connected: '已连接', disconnected: '未连接', disabled: '调试未启用' }[value] || value || '未知';
  }

  function RuntimePage({ runtime, environment, toolNames, toast, handleAuthError, onRefreshRuntime, onFinished, navigate, preset, tab, onTabChange, confirm, copyText }) {
    const has = name => toolNames.includes(name);
    const [busy, setBusy] = useState('');
    const [windowOut, setWindowOut] = useState(null);
    const [shotImg, setShotImg] = useState('');
    const [launchForm, setLaunchForm] = useState({ appid: (preset && preset.appid) || '', name: (preset && preset.name) || '', path: '', cfg_path: '', seconds: '', wait_seconds: '90', bridge_appid: '', hide_window: false, reuse_if_running: true, force_two_hop: false });
    const [launchOut, setLaunchOut] = useState(null);
    const [evalCode, setEvalCode] = useState('({ title: document.title, url: location.href })');
    const [evalAwait, setEvalAwait] = useState(false);
    const [evalOut, setEvalOut] = useState(null);
    const [cdpMethod, setCdpMethod] = useState('Runtime.evaluate');
    const [cdpParams, setCdpParams] = useState('{\n  "expression": "document.title",\n  "returnByValue": true\n}');
    const [cdpOut, setCdpOut] = useState(null);
    const [diagKind, setDiagKind] = useState('network');
    const [diagLimit, setDiagLimit] = useState('50');
    const [diagOut, setDiagOut] = useState(null);
    const [shotOpts, setShotOpts] = useState({ format: 'jpeg', max_width: '960', grid: false, inline: true });
    const [shotOut, setShotOut] = useState(null);
    const [androidMode, setAndroidMode] = useState(true);
    const [androidOut, setAndroidOut] = useState(null);
    const [androidBusy, setAndroidBusy] = useState(false);

    const applyAndroid = async value => {
      if (!has('platform.spoof')) { setAndroidOut({ error: '当前未加载 platform.spoof，请确认启动时未传 -debug=false。' }); return; }
      setAndroidBusy(true);
      setAndroidOut({ loading: true });
      try {
        const data = await api('platform.spoof', { value: value ? 'android' : 'windows' });
        setAndroidOut({ data });
        toast(value ? '已开启安卓模式' : '已恢复桌面平台标识');
        if (onFinished) await onFinished();
      } catch (err) {
        if (!handleAuthError(err)) { setAndroidOut({ error: err.message }); toast(err.message, 'error'); }
      } finally { setAndroidBusy(false); }
    };

    const runTool = async (label, name, args, setter, after) => {
      if (!has(name)) { setter({ error: '当前未加载工具 ' + name }); return; }
      setter({ loading: true });
      setBusy(label);
      try {
        const data = await api(name, args || {});
        setter({ data });
        if (after) await after(data);
      } catch (err) {
        if (handleAuthError(err)) return;
        setter({ error: err.message });
      } finally { setBusy(''); }
    };

    const submitLaunch = async event => {
      event.preventDefault();
      const f = launchForm;
      if (!f.appid.trim() && !f.name.trim() && !f.cfg_path.trim()) { toast('请填写 AppID、精确名称或启动配置', 'error'); return; }
      const args = {};
      if (f.appid.trim()) args.appid = f.appid.trim();
      if (f.name.trim()) args.name = f.name.trim();
      if (f.path.trim()) args.path = f.path.trim();
      if (f.cfg_path.trim()) args.cfg_path = f.cfg_path.trim();
      if (f.seconds.trim() !== '') args.seconds = Number(f.seconds);
      if (f.wait_seconds.trim() !== '') args.wait_seconds = Number(f.wait_seconds);
      if (f.hide_window) args.hide_window = true;
      if (f.reuse_if_running) args.reuse_if_running = true;
      if (f.force_two_hop) args.force_two_hop = true;
      if (f.bridge_appid.trim()) args.bridge_appid = f.bridge_appid.trim();
      await runTool('launch', 'launch', args, setLaunchOut, async data => {
        toast(data && data.started ? '小程序已启动' : '启动请求已提交');
        if (onRefreshRuntime) await onRefreshRuntime();
        if (onFinished) await onFinished();
      });
    };

    const runEval = () => {
      if (!evalCode.trim()) { setEvalOut({ error: '请输入 JavaScript 表达式' }); return; }
      runTool('eval', 'cdp_evaluate', { expression: evalCode, await_promise: evalAwait }, setEvalOut);
    };

    const runCdpSend = () => {
      let params;
      try { params = cdpParams.trim() ? JSON.parse(cdpParams) : {}; } catch (e) { setCdpOut({ error: 'params 不是合法 JSON：' + e.message }); return; }
      if (!cdpMethod.trim()) { setCdpOut({ error: '请输入 CDP 方法' }); return; }
      runTool('cdp', 'cdp_send', { method: cdpMethod.trim(), params }, setCdpOut);
    };

    const runDiag = () => {
      const limit = Math.max(1, Math.min(200, Number(diagLimit) || 50));
      let name = diagKind;
      let args = { limit };
      if (diagKind === 'network') { name = 'network'; args = { limit, action: 'list' }; }
      else if (diagKind === 'network_failed') { name = 'network'; args = { limit, action: 'list', only_failed: true }; }
      else if (diagKind === 'network_summary') { name = 'network'; args = { action: 'summary' }; }
      else if (diagKind === 'console') { name = 'console.list'; }
      runTool('diag', name, args, setDiagOut);
    };

    const takeShot = async () => {
      setShotImg('');
      await runTool('shot', 'applet.screenshot', {
        format: shotOpts.format, max_width: Number(shotOpts.max_width) || 960,
        grid: !!shotOpts.grid, return_base64: !!shotOpts.inline,
      }, setShotOut, async data => {
        if (!data || data.base64 || !data.path) return;
        try {
          const img = await api('image', { path: data.path });
          if (img && img.data_url) setShotImg(img.data_url);
        } catch (err) {
          if (!handleAuthError(err)) toast(err.message, 'error');
        }
      });
    };

    const resetLaunchForm = () => setLaunchForm({ appid: '', name: '', path: '', cfg_path: '', seconds: '', wait_seconds: '90', bridge_appid: '', hide_window: false, reuse_if_running: true, force_two_hop: false });
    const rt = (runtime && runtime.data) || {};
    const env = environment || null;
    const displaySourceLabel = { xvfb: 'Xvfb 虚拟显示', displayserver: 'DISPLAY', wayland: 'Wayland', configured: '参数指定', none: '未配置' }[env && env.display_source] || (env && env.display_source) || '未知';
    const shotData = shotOut && shotOut.data;
    const shotSrc = shotImg || (shotData && shotData.base64 ? `data:image/${shotData.format === 'png' ? 'png' : 'jpeg'};base64,${shotData.base64}` : '');
    const sessions = Array.isArray(rt.sessions) ? rt.sessions : [];
    const activeSid = rt.active_session || (sessions.find(s => s.active) || {}).session_id || rt.appid || '';
    const activeSession = sessions.find(s => s.session_id === activeSid) || null;
    const switchSession = async sid => {
      if (!sid || sid === activeSid) return;
      try {
        const res = await api('cdp_select', { session_id: sid });
        if (res && res.ok === false) throw new Error(res.error || '切换会话失败');
        setShotImg('');
        setShotOut(null);
        setWindowOut(null);
        toast('已切换到 ' + sid);
        await onRefreshRuntime();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      }
    };
    const closeSession = sid => {
      if (!sid) return;
      const run = async () => {
        try {
          await api('close_runtime', { session_id: sid });
          toast('已关闭 ' + sid);
          await onRefreshRuntime();
        } catch (err) {
          if (!handleAuthError(err)) toast(err.message, 'error');
        }
      };
      if (confirm) confirm('关闭小程序会话', `确认关闭 ${sid}？将关闭该小程序的窗口与调试目标，其他会话不受影响；关闭最后一个会话后宿主停止。`, '关闭会话', run);
      else run();
    };
    const copyDevtools = async url => {
      if (!url || !copyText) return;
      const copied = await copyText(url);
      if (copied) toast('DevTools 地址已复制');
    };
    const tabs = [
      { id: 'overview', label: '概览', icon: 'LayoutDashboard' },
      { id: 'launch', label: '启动小程序', icon: 'PlayCircle' },
      { id: 'window', label: '截图与窗口', icon: 'Camera' },
      { id: 'cdp', label: 'CDP 调试', icon: 'Terminal' },
      { id: 'events', label: '事件与网络', icon: 'Activity' },
    ];
    const tabIntro = {
      overview: '查看宿主、运行时、显示环境与调试连接状态。',
      launch: '按 AppID、精确名称或现有启动配置打开小程序，在线启动需要已登录账号。',
      window: '截取当前可见的 X11 小程序窗口，或检查窗口可见性与页面活动摘要。',
      cdp: '在当前调试会话中执行 JavaScript 表达式，或发送原始 CDP 命令。',
      events: '读取当前调试会话的网络事件、生命周期事件与控制台级别记录。',
    }[tab];

    return html`
      <div class="page-head">
        <p>${tabIntro}</p>
        <div class="actions-row">
          <span class=${'badge ' + (rt.host === 'running' || rt.host === 'ready' ? 'badge-ok' : rt.host === 'error' || rt.host === 'exited' ? 'badge-bad' : 'badge-muted')}>${runtimeHostLabel(rt.host || 'stopped')}${rt.appid ? ' · ' + rt.appid : ''}</span>
          <button type="button" class="btn btn-outline btn-sm" onClick=${onRefreshRuntime} disabled=${runtime && runtime.loading}>
            <${Icon} name="RefreshCw" size=${15} className=${runtime && runtime.loading ? 'spin' : ''} />刷新状态
          </button>
        </div>
      </div>

      <${PageTabs} tabs=${tabs} value=${tab} onChange=${onTabChange} />

      ${sessions.length > 0 && html`
        <section class="card session-card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Layers" size=${18} />运行中的小程序 (${sessions.length})</div>
              <div class="card-sub">同一账号的小程序共享一个登录宿主；每个会话拥有独立 X11 窗口与 CDP 调试目标。点击切换当前会话，截图与 CDP 工具作用于当前会话。</div>
            </div>
          </div>
          <div class="session-list">
            ${sessions.map(s => html`
              <div key=${s.session_id} class=${'session-item' + (s.session_id === activeSid ? ' active' : '')}>
                <button type="button" class="session-pick" onClick=${() => switchSession(s.session_id)} title=${'切换到 ' + s.session_id}>
                  <span class=${'session-dot' + (s.ready ? ' ready' : '')}></span>
                  <span class="session-main">
                    <span class="mono">${s.session_id}</span>
                    <span class="session-meta">${s.active ? '当前会话' : (s.ready ? '调试就绪' : runtimeHostLabel(s.host))}${s.pid ? ' · PID ' + s.pid : ''}${s.slot ? ' · 槽位 ' + s.slot : ''}</span>
                  </span>
                </button>
                ${s.devtools_url ? html`<a class="btn btn-outline btn-xs" href=${s.devtools_url} target="_blank" rel="noopener">打开 DevTools</a>` : null}
                <button type="button" class="btn btn-ghost btn-xs" title="关闭该会话" onClick=${() => closeSession(s.session_id)}>关闭</button>
              </div>
            `)}
          </div>
        </section>
      `}

      ${!has('launch') && html`
        <div class="alert"><${Icon} name="CircleAlert" size=${17} /><span>当前进程未加载运行时工具。请确认使用默认参数启动（不要传 -host ""），并已安装 Linux RadiumWMPF 运行时（默认 /opt/wechat/RadiumWMPF）。</span></div>
      `}
      ${runtime && runtime.error && has('launch') && html`
        <div class="alert"><${Icon} name="CircleAlert" size=${17} /><span>读取运行时状态失败：${runtime.error}</span></div>
      `}

      ${tab === 'overview' && html`
        <div class="stat-grid">
          <${StatCard} icon="Server" label="宿主状态" value=${runtime && runtime.loading ? '刷新中…' : runtimeHostLabel(rt.host)} hint=${rt.pid ? `PID ${rt.pid}` : (rt.started ? '运行中' : '尚未启动宿主')} />
          <${StatCard} icon="Smartphone" tone="blue" label="当前小程序" value=${rt.appid || '—'} hint=${rt.ready ? '调试已就绪' : (rt.started ? '已启动，等待调试就绪' : '等待启动')} />
          <${StatCard} icon="Bug" tone="violet" label="调试连接" value=${cdpLabel(rt.cdp)} hint=${env && env.debug ? '调试桥已启用' : '调试桥未启用'} />
          <${StatCard} icon="Monitor" tone="amber" label="显示环境" value=${env ? (env.display || '未配置') : '读取中…'} hint=${env ? (displaySourceLabel + (env.xvfb_available ? ' · Xvfb 可用' : '')) : ''} />
        </div>

        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="ListChecks" size=${18} />环境诊断</div>
              <div class="card-sub">打开小程序时会按需自动启动运行时宿主；这里用于区分未登录、缺少运行时、缺少显示或未加载工具等原因。</div>
            </div>
            <button type="button" class="btn btn-ghost btn-sm" onClick=${onRefreshRuntime}><${Icon} name="RefreshCw" size=${14} />重新检测</button>
          </div>
          <div class="env-grid">
            <div class="env-card">
              <div class="env-head"><span>运行时宿主</span><span class=${'badge ' + (env && env.host_configured ? 'badge-ok' : 'badge-muted')}>${env ? (env.host_configured ? '已配置' : '未配置') : '读取中'}</span></div>
              <div class="env-value mono">${env ? (env.host_configured ? (env.host_path || '已配置') : '未配置') : '读取中…'}</div>
              <div class="env-note">${env && env.debug ? '调试桥已启用' : '调试桥未启用'}</div>
            </div>
            <div class="env-card">
              <div class="env-head"><span>RadiumWMPF 运行时</span><span class=${'badge ' + (env && env.runtime_present ? 'badge-ok' : 'badge-bad')}>${env ? (env.runtime_present ? '已检测到' : '未检测到') : '读取中'}</span></div>
              <div class="env-value mono">${env && env.runtime_dir ? env.runtime_dir : '—'}</div>
              <div class="env-note">可用 -runtime 指定其他运行时目录</div>
            </div>
            <div class="env-card">
              <div class="env-head"><span>显示服务</span><span class=${'badge ' + (env && env.display ? 'badge-ok' : 'badge-bad')}>${displaySourceLabel}</span></div>
              <div class="env-value mono">${env ? (env.display || '未配置') : '读取中…'}</div>
              <div class="env-note">${env && env.wayland_display ? 'Wayland 会话：' + env.wayland_display : '运行时以 --ozone-platform=x11 启动'}</div>
            </div>
            <div class="env-card">
              <div class="env-head"><span>Xvfb 虚拟显示</span><span class=${'badge ' + (env && env.xvfb_available ? 'badge-ok' : 'badge-muted')}>${env ? (env.xvfb_available ? '已安装' : '未安装') : '—'}</span></div>
              <div class="env-value">${env && env.display_source === 'xvfb' ? '当前正在使用 Xvfb' : '无 DISPLAY 时自动启动'}</div>
              <div class="env-note">-xvfb=false 可关闭自动启动</div>
            </div>
            <div class="env-card">
              <div class="env-head"><span>工程扫描 / NetLog</span><span class=${'badge ' + (env && (env.project_dir || env.netlog_dir) ? 'badge-ok' : 'badge-muted')}>${env && env.project_dir && env.netlog_dir ? '均已配置' : (env && (env.project_dir || env.netlog_dir) ? '部分已配置' : '未配置')}</span></div>
              <div class="env-value mono">${env && env.project_dir ? env.project_dir : (env && env.netlog_dir ? env.netlog_dir : '—')}</div>
              <div class="env-note">通过 -project / -netlog-dir 追加对应工具</div>
            </div>
            <div class="env-card">
              <div class="env-head"><span>已加载工具</span><span class="badge badge-info">${has('launch') ? toolNames.length + ' 个' : '运行时未加载'}</span></div>
              <div class="env-value">${has('launch') ? '可启动与调试小程序' : '仅账号 / 目录 / 导出'}</div>
              <div class="env-note">${env && env.profile_dir ? '配置目录：' + env.profile_dir : '配置目录位于用户 profile'}</div>
            </div>
          </div>
        </section>
      `}

      ${tab === 'launch' && html`
        <div>
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="PlayCircle" size=${18} />打开并调试</div>
                <div class="card-sub">可填 AppID 或本机索引中的精确名称；在线启动需要已登录账号。</div>
              </div>
            </div>
            <form class="stack form-stack" onSubmit=${submitLaunch}>
              <div class="form-grid">
                <label class="field"><span class="label">AppID</span>
                  <input class="input mono" value=${launchForm.appid} placeholder="wx 开头的 18 位 AppID"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, appid: e.target.value }))} /></label>
                <label class="field"><span class="label">或精确名称</span>
                  <input class="input" value=${launchForm.name} placeholder="例如：美团（仅支持唯一全名）"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, name: e.target.value }))} /></label>
                <label class="field"><span class="label">入口路径（可选）</span>
                  <input class="input" value=${launchForm.path} placeholder="pages/index/index"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, path: e.target.value }))} /></label>
                <label class="field"><span class="label">启动配置 cfg_path（可选）</span>
                  <input class="input mono" value=${launchForm.cfg_path} placeholder="已有 cfg 文件路径，填写后不再在线申请"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, cfg_path: e.target.value }))} /></label>
                <label class="field"><span class="label">会话时长（秒，0=不限）</span>
                  <input class="input" type="number" min="0" value=${launchForm.seconds} placeholder="留空保持复用会话原期限"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, seconds: e.target.value }))} /></label>
                <label class="field"><span class="label">等待超时（秒，1-600）</span>
                  <input class="input" type="number" min="1" max="600" value=${launchForm.wait_seconds}
                    onInput=${e => setLaunchForm(prev => ({ ...prev, wait_seconds: e.target.value }))} /></label>
                <label class="field span-2"><span class="label">二跳桥接 AppID（可选）</span>
                  <input class="input mono" value=${launchForm.bridge_appid} placeholder="默认 wx1644df8e4fe6f725"
                    onInput=${e => setLaunchForm(prev => ({ ...prev, bridge_appid: e.target.value }))} /></label>
              </div>
              <div class="check-row">
                <label class="check"><input type="checkbox" checked=${launchForm.hide_window} onChange=${e => setLaunchForm(prev => ({ ...prev, hide_window: e.target.checked }))} />隐藏窗口</label>
                <label class="check"><input type="checkbox" checked=${launchForm.reuse_if_running} onChange=${e => setLaunchForm(prev => ({ ...prev, reuse_if_running: e.target.checked }))} />已运行则复用</label>
                <label class="check"><input type="checkbox" checked=${launchForm.force_two_hop} onChange=${e => setLaunchForm(prev => ({ ...prev, force_two_hop: e.target.checked }))} />强制二跳</label>
              </div>
              <div class="actions-row">
                <button type="submit" class="btn btn-primary" disabled=${busy === 'launch' || !has('launch')}>
                  <${Icon} name=${busy === 'launch' ? 'LoaderCircle' : 'Play'} size=${15} className=${busy === 'launch' ? 'spin' : ''} />${busy === 'launch' ? '正在启动…' : '打开并调试'}
                </button>
                <button type="button" class="btn btn-outline" onClick=${() => navigate('catalog')}>去目录与搜索查找</button>
                <button type="button" class="btn btn-ghost" onClick=${resetLaunchForm}>重置</button>
              </div>
            </form>
            <${ToolResult} out=${launchOut} />
            <div class="sub-panel mt-3">
              <div class="sub-panel-row">
                <label class="check" title="勾选后小程序看到的 platform 为 android，用于绕过手机端限制；通过 platform.spoof 真实设置">
                  <input type="checkbox" checked=${androidMode} disabled=${androidBusy || !has('platform.spoof')}
                    onChange=${e => { setAndroidMode(e.target.checked); applyAndroid(e.target.checked); }} />以安卓模式打开（platform.spoof）
                </label>
                <button type="button" class="btn btn-outline btn-sm" disabled=${androidBusy || !has('platform.spoof')} onClick=${() => applyAndroid(androidMode)}>重新应用平台标识</button>
              </div>
              <p class="field-hint">这是全局平台标识，通过真实工具 <span class="mono">platform.spoof</span> 设置；工具未加载时不影响启动，可到动态分析 → 平台与工程页处理。</p>
              <${ToolResult} out=${androidOut} />
            </div>
            ${activeSession && activeSession.devtools_url && html`
              <div class="actions-row mt-3">
                <a class="btn btn-outline btn-sm" href=${activeSession.devtools_url} target="_blank" rel="noopener">
                  <${Icon} name="ExternalLink" size=${15} />打开 DevTools（当前会话）
                </a>
                <button type="button" class="btn btn-ghost btn-sm" onClick=${() => copyDevtools(activeSession.devtools_url)}>复制调试地址</button>
              </div>
            `}
          </section>
        </div>
      `}

      ${tab === 'window' && html`
        <div class="grid-2 even">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Camera" size=${18} />窗口截图</div>
                <div class="card-sub">截取当前可见且无遮挡的 X11 小程序窗口；纯 Wayland 不支持窗口操作。</div>
              </div>
            </div>
            <div class="form-grid">
              <div class="field"><span class="label">图片格式</span>
                <${Dropdown} value=${shotOpts.format} ariaLabel="图片格式" options=${[{ value: 'jpeg', label: 'JPEG' }, { value: 'png', label: 'PNG' }]}
                  onChange=${value => setShotOpts(prev => ({ ...prev, format: value }))} />
              </div>
              <label class="field"><span class="label">最大宽度</span>
                <input class="input" type="number" min="1" max="8192" value=${shotOpts.max_width}
                  onInput=${e => setShotOpts(prev => ({ ...prev, max_width: e.target.value }))} /></label>
            </div>
            <div class="check-row mt-3">
              <label class="check"><input type="checkbox" checked=${shotOpts.grid} onChange=${e => setShotOpts(prev => ({ ...prev, grid: e.target.checked }))} />叠加 100px 网格</label>
              <label class="check"><input type="checkbox" checked=${shotOpts.inline} onChange=${e => setShotOpts(prev => ({ ...prev, inline: e.target.checked }))} />内联返回图片（≤35 KiB）</label>
            </div>
            <div class="actions-row mt-3">
              <button type="button" class="btn btn-primary btn-sm" disabled=${busy === 'shot' || !has('applet.screenshot')} onClick=${takeShot}>
                <${Icon} name=${busy === 'shot' ? 'LoaderCircle' : 'Camera'} size=${15} className=${busy === 'shot' ? 'spin' : ''} />截图
              </button>
            </div>
            ${shotSrc && html`<div class="shot-preview"><img src=${shotSrc} alt="当前小程序截图" /></div>`}
            ${shotOut && !shotSrc && shotOut.data && shotOut.data.path && html`<p class="qr-hint mt-3">截图已保存：<span class="mono">${shotOut.data.path}</span></p>`}
            <${ToolResult} out=${shotOut} />
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="ScanSearch" size=${18} />窗口与页面检查</div>
                <div class="card-sub">检查窗口可见性、调试就绪状态和页面活动摘要。</div>
              </div>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('applet.inspect')} onClick=${() => runTool('inspect', 'applet.inspect', { depth: 'light' }, setWindowOut)}>
                <${Icon} name="ScanSearch" size=${15} />检查窗口
              </button>
              <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('applet.recon')} onClick=${() => runTool('recon', 'applet.recon', {}, setWindowOut)}>
                <${Icon} name="Radar" size=${15} />页面侦察
              </button>
            </div>
            <${ToolResult} out=${windowOut} />
          </section>
        </div>
      `}

      ${tab === 'cdp' && html`
        <section class="card devtools-card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Bug" size=${18} />浏览器 DevTools</div>
              <div class="card-sub">${activeSession ? '当前会话：' + activeSession.session_id + '。在浏览器中打开完整 DevTools 前端并直接调试该会话。' : '启动小程序后可在此打开 DevTools 前端。'}</div>
            </div>
            ${activeSession && activeSession.devtools_url && html`
              <div class="actions-row">
                <a class="btn btn-primary btn-sm" href=${activeSession.devtools_url} target="_blank" rel="noopener">
                  <${Icon} name="ExternalLink" size=${15} />打开 DevTools
                </a>
                <button type="button" class="btn btn-outline btn-sm" onClick=${() => copyDevtools(activeSession.devtools_url)}>复制地址</button>
              </div>
            `}
          </div>
          ${activeSession && activeSession.devtools_url && html`
            <a class="devtools-url mono" href=${activeSession.devtools_url} target="_blank" rel="noopener">${activeSession.devtools_url}</a>
          `}
          ${activeSession && activeSession.devtools_error && html`
            <div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>DevTools 前端不可用：${activeSession.devtools_error}</span></div>
          `}
          ${activeSession && !activeSession.devtools_url && !activeSession.devtools_error && html`
            <p class="card-sub">当前会话没有可用的 DevTools 地址（调试桥可能尚未就绪）。</p>
          `}
        </section>
        <div class="grid-2 even">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Terminal" size=${18} />执行 JavaScript</div>
                <div class="card-sub">通过 <span class="mono">cdp_evaluate</span> 在顶层页面执行表达式并返回结果。</div>
              </div>
            </div>
            <div class="stack form-stack">
              <label class="field"><span class="label">JavaScript 表达式</span>
                <textarea class="code-area" rows="6" value=${evalCode} onInput=${e => setEvalCode(e.target.value)}></textarea></label>
              <div class="actions-row">
                <label class="check"><input type="checkbox" checked=${evalAwait} onChange=${e => setEvalAwait(e.target.checked)} />等待 Promise 完成</label>
                <button type="button" class="btn btn-primary btn-sm" disabled=${busy === 'eval' || !has('cdp_evaluate')} onClick=${runEval}>
                  <${Icon} name=${busy === 'eval' ? 'LoaderCircle' : 'Play'} size=${15} className=${busy === 'eval' ? 'spin' : ''} />执行脚本
                </button>
              </div>
            </div>
            <${ToolResult} out=${evalOut} />
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Send" size=${18} />发送 CDP 命令</div>
                <div class="card-sub">通过 <span class="mono">cdp_send</span> 调用其他 CDP 域，params 必须是 JSON 对象。</div>
              </div>
            </div>
            <div class="stack form-stack">
              <label class="field"><span class="label">CDP 方法</span>
                <input class="input mono" value=${cdpMethod} onInput=${e => setCdpMethod(e.target.value)} placeholder="Network.enable" /></label>
              <label class="field"><span class="label">params（JSON 对象）</span>
                <textarea class="code-area" rows="6" value=${cdpParams} onInput=${e => setCdpParams(e.target.value)}></textarea></label>
              <div class="actions-row">
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy === 'cdp' || !has('cdp_send')} onClick=${runCdpSend}>
                  <${Icon} name=${busy === 'cdp' ? 'LoaderCircle' : 'Send'} size=${15} className=${busy === 'cdp' ? 'spin' : ''} />发送 CDP 命令
                </button>
              </div>
            </div>
            <${ToolResult} out=${cdpOut} />
          </section>
        </div>
      `}

      ${tab === 'events' && html`
        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Activity" size=${18} />事件、网络与控制台</div>
              <div class="card-sub">只返回事件摘要、级别和状态码，不包含正文、网址或请求头。</div>
            </div>
          </div>
          <div class="form-grid compact-form">
            <div class="field"><span class="label">读取类型</span>
              <${Dropdown} value=${diagKind} ariaLabel="读取类型" options=${[
                { value: 'network', label: '网络事件列表（network）' },
                { value: 'network_failed', label: '仅失败请求（network only_failed）' },
                { value: 'network_summary', label: '网络状态汇总（network summary）' },
                { value: 'cdp_events', label: 'CDP 生命周期事件（cdp_events）' },
                { value: 'console', label: '控制台记录（console.list）' },
              ]} onChange=${setDiagKind} />
            </div>
            <label class="field"><span class="label">最大条数（1-200）</span>
              <input class="input" type="number" min="1" max="200" value=${diagLimit} onInput=${e => setDiagLimit(e.target.value)} /></label>
          </div>
          <div class="actions-row mt-3">
            <button type="button" class="btn btn-primary btn-sm" disabled=${busy === 'diag' || !has(diagKind === 'console' ? 'console.list' : diagKind === 'cdp_events' ? 'cdp_events' : 'network')} onClick=${runDiag}>
              <${Icon} name=${busy === 'diag' ? 'LoaderCircle' : 'RefreshCw'} size=${15} className=${busy === 'diag' ? 'spin' : ''} />读取
            </button>
          </div>
          <${ToolResult} out=${diagOut} />
        </section>
      `}
    `;
  }

  function DynamicPage({ toolNames, toast, handleAuthError, confirm, onFinished, navigate, copyText, tab, onTabChange }) {
    const has = name => toolNames.includes(name);
    const [scripts, setScripts] = useState({ loading: false, items: [], error: '' });
    const [usForm, setUsForm] = useState({ id: '', name: '', source: '', match: '', runAt: 'document_start', injectInto: 'page' });
    const [usOut, setUsOut] = useState(null);
    const [usBusy, setUsBusy] = useState(false);
    const [wxCategory, setWxCategory] = useState('');
    const [wxList, setWxList] = useState({ loading: false, items: [], error: '' });
    const [wxOut, setWxOut] = useState(null);
    const [cloudList, setCloudList] = useState({ loading: false, items: [], error: '' });
    const [cloudOut, setCloudOut] = useState(null);
    const [platform, setPlatform] = useState('windows');
    const [platformOut, setPlatformOut] = useState(null);
    const [projectOut, setProjectOut] = useState(null);
    const [netlogOut, setNetlogOut] = useState(null);
    const [busy, setBusy] = useState('');
    const [routes, setRoutes] = useState({ loading: false, items: [], error: '' });
    const [routeFilter, setRouteFilter] = useState('');
    const [routePath, setRoutePath] = useState('');
    const [routeOut, setRouteOut] = useState(null);
    const [guardOn, setGuardOn] = useState(false);
    const [scanFindings, setScanFindings] = useState({ loading: false, items: [], error: '' });
    const [scanOut, setScanOut] = useState(null);
    const [rulesOpen, setRulesOpen] = useState(false);
    const [rules, setRules] = useState({ loading: false, items: [], error: '' });
    const [ruleForm, setRuleForm] = useState({ name: '', pattern: '', severity: 'info' });

    const call = async (label, name, args, setter, after) => {
      if (!has(name)) { setter({ error: '当前未加载工具 ' + name }); return null; }
      if (setter) setter({ loading: true });
      setBusy(label);
      try {
        const data = await api(name, args || {});
        if (setter) setter({ data });
        if (after) await after(data);
        return data;
      } catch (err) {
        if (handleAuthError(err)) return null;
        if (setter) setter({ error: err.message });
        toast(err.message, 'error');
        return null;
      } finally { setBusy(''); }
    };

    const loadScripts = async () => {
      if (!has('userscript.list')) { setScripts({ loading: false, items: [], error: '当前未加载 userscript 工具' }); return; }
      setScripts(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const res = await api('userscript.list', {});
        setScripts({ loading: false, items: Array.isArray(res.scripts) ? res.scripts : [], error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setScripts({ loading: false, items: [], error: err.message });
      }
    };

    const loadRoutes = async () => {
      if (!has('route.list')) { setRoutes({ loading: false, items: [], error: '当前未加载 route.list' }); return; }
      setRoutes(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const res = await api('route.list', {});
        let items = Array.isArray(res && res.routes) ? res.routes : [];
        if (!items.length && res && Array.isArray(res.pages)) {
          items = res.pages.map(page => ({
            appid: '',
            path: page.path || '',
            category: page.tab ? 'tab' : page.subpackage ? 'subpackage' : 'page',
          }));
        }
        setRoutes({ loading: false, items, error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setRoutes({ loading: false, items: [], error: err.message });
      }
    };

    const loadGuard = async () => {
      if (!has('route.guard')) return;
      call('guard', 'route.guard', {}, setRouteOut, data => {
        if (data && typeof data.enabled === 'boolean') setGuardOn(data.enabled);
      });
    };

    const routeNavigate = path => {
      if (!path || !path.trim()) { toast('请输入路由路径', 'error'); return; }
      if (!has('route.navigate')) { setRouteOut({ error: '当前未加载 route.navigate，请确认运行时已加载。' }); return; }
      call('routenav', 'route.navigate', { path: path.trim(), method: 'reLaunch' }, setRouteOut, () => toast('已请求跳转：' + path.trim()));
    };

    const toggleGuard = enabled => {
      if (!has('route.guard')) { setRouteOut({ error: '当前未加载 route.guard，请确认运行时已加载。' }); return; }
      call('guard', 'route.guard', { enabled }, setRouteOut, () => {
        setGuardOn(enabled);
        toast('跳转守卫已' + (enabled ? '开启' : '关闭'));
      });
    };

    const runScan = async () => {
      if (!has('scan.run')) { setScanFindings({ loading: false, items: [], error: '当前未加载 scan.run' }); return; }
      setScanFindings({ loading: true, items: [], error: '' });
      try {
        const res = await api('scan.run', {});
        if (res && res.ok === false) throw new Error(res.reason || res.message || '扫描失败');
        setScanFindings({ loading: false, items: Array.isArray(res.findings) ? res.findings : [], error: '' });
        toast('敏感扫描完成');
        if (onFinished) await onFinished();
      } catch (err) {
        if (handleAuthError(err)) return;
        setScanFindings({ loading: false, items: [], error: err.message });
        toast(err.message, 'error');
      }
    };

    const loadRules = async () => {
      if (!has('scan.rules')) { setRules({ loading: false, items: [], error: '当前未加载 scan.rules' }); return; }
      setRules(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const res = await api('scan.rules', { action: 'list' });
        setRules({ loading: false, items: Array.isArray(res.rules) ? res.rules : [], error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setRules({ loading: false, items: [], error: err.message });
      }
    };

    const ruleAction = async (args, message) => {
      try {
        const data = await api('scan.rules', args);
        setScanOut({ data });
        toast(message);
        await loadRules();
      } catch (err) {
        if (!handleAuthError(err)) { setScanOut({ error: err.message }); toast(err.message, 'error'); }
      }
    };

    useEffect(() => {
      if (!toolNames.length) return;
      if (has('userscript.list')) loadScripts();
      if (has('route.list')) loadRoutes();
      if (has('route.guard')) loadGuard();
    }, [toolNames.length]);

    const submitScript = async () => {
      if (!usForm.name.trim() || !usForm.source.trim()) { toast('请填写脚本名称和源码', 'error'); return; }
      const match = usForm.match.split(/[\s,，]+/).map(item => item.trim()).filter(Boolean);
      const args = { name: usForm.name.trim(), source: usForm.source, match, runAt: usForm.runAt };
      let tool = 'userscript.add';
      if (usForm.id) { tool = 'userscript.update'; args.id = usForm.id; }
      else args.injectInto = usForm.injectInto.trim() || 'page';
      setUsBusy(true);
      setUsOut({ loading: true });
      try {
        const data = await api(tool, args);
        setUsOut({ data });
        toast(usForm.id ? '脚本已更新' : '脚本已添加');
        setUsForm({ id: '', name: '', source: '', match: '', runAt: 'document_start', injectInto: 'page' });
        await loadScripts();
      } catch (err) {
        if (!handleAuthError(err)) { setUsOut({ error: err.message }); toast(err.message, 'error'); }
      } finally { setUsBusy(false); }
    };

    const editScript = async script => {
      try {
        const res = await api('userscript.get', { id: script.id });
        const data = (res && res.script) || script;
        setUsForm({
          id: script.id, name: data.name || script.name || '', source: (res && res.source) || '',
          match: Array.isArray(data.match) ? data.match.join(', ') : '', runAt: data.runAt || 'document_start',
          injectInto: data.injectInto || 'page',
        });
        toast('已载入脚本源码，可在下方修改后点击保存');
      } catch (err) { if (!handleAuthError(err)) toast(err.message, 'error'); }
    };

    const scriptAction = async (tool, args, message) => {
      try {
        const data = await api(tool, args);
        setUsOut({ data });
        toast(message);
        if (tool !== 'userscript.reload') await loadScripts();
      } catch (err) { if (!handleAuthError(err)) { setUsOut({ error: err.message }); toast(err.message, 'error'); } }
    };

    const loadWxapi = async (category = wxCategory) => {
      if (!has('wxapi.list')) { setWxList({ loading: false, items: [], error: '当前未加载 wxapi 工具' }); return; }
      setWxList(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const args = {};
        if (category) args.category = category;
        const res = await api('wxapi.list', args);
        setWxList({ loading: false, items: Array.isArray(res.calls) ? res.calls : [], error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setWxList({ loading: false, items: [], error: err.message });
      }
    };

    const loadCloud = async () => {
      if (!has('cloud_capture.list')) { setCloudList({ loading: false, items: [], error: '当前未加载 cloud_capture 工具' }); return; }
      setCloudList(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const res = await api('cloud_capture.list', {});
        setCloudList({ loading: false, items: Array.isArray(res.calls) ? res.calls : [], error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setCloudList({ loading: false, items: [], error: err.message });
      }
    };

    const replayWx = callItem => call('wxreplay', 'wxapi.replay', { api: callItem.api, data: callItem.args || {} }, setWxOut, () => toast('已提交重放'));
    const deleteWx = callItem => call('wxdelete', 'wxapi.delete', { ids: [callItem.id] }, setWxOut, async () => { toast('已删除记录'); await loadWxapi(); });
    const replayCloud = callItem => call('cloudreplay', 'cloud_capture.replay', { name: callItem.name, data: callItem.args || {} }, setCloudOut, () => toast('已提交云函数重放'));
    const deleteCloud = callItem => call('clouddelete', 'cloud_capture.delete', { ids: [callItem.id] }, setCloudOut, async () => { toast('已删除记录'); await loadCloud(); });

    const tabs = [
      { id: 'userscript', label: 'Userscript', icon: 'FileCode2' },
      { id: 'wxapi', label: 'wxapi 捕获', icon: 'Radio' },
      { id: 'cloud', label: '云函数捕获', icon: 'Cloud' },
      { id: 'route', label: '路由地图', icon: 'Route' },
      { id: 'scan', label: '敏感扫描', icon: 'ShieldAlert' },
      { id: 'platform', label: '平台与工程', icon: 'SlidersHorizontal' },
    ];
    const tabIntro = {
      userscript: '管理持久 Userscript：脚本会按 AppID 自动注入到当前或新打开的小程序页面。',
      wxapi: 'wx.request / storage / native bridge 捕获默认自动开启，查看记录并提交重放。',
      cloud: '云函数捕获默认自动开启，查看 wx.cloud.callFunction 调用记录，可选择重放或删除。',
      route: '路由清单、手动跳转与跳转守卫，全部由 route.list / route.navigate / route.guard 真实工具驱动；Linux 原生跳转采用 reLaunch。',
      scan: '使用 scan.rules / scan.run / scan.report 管理脱敏规则、扫描当前工程并查看结果；日志只记录位置和类别。',
      platform: '切换原生平台标识，以及使用工程扫描、路由清单和 NetLog 汇总。',
    }[tab];

    return html`
      <div class="page-head">
        <p>${tabIntro}</p>
      </div>

      <${PageTabs} tabs=${tabs} value=${tab} onChange=${onTabChange} />

      ${!has('userscript.add') && html`
        <div class="alert"><${Icon} name="CircleAlert" size=${17} /><span>当前未加载动态分析工具，请确认启动时没有传 -debug=false，且已启用运行时。</span></div>
      `}

      ${tab === 'userscript' && html`
        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="FileCode2" size=${18} />已保存脚本</div>
                <div class="card-sub">启用后按匹配 AppID 注入；新增或修改后需重新加载到页面才会作用于当前目标。</div>
              </div>
              <div class="actions-row">
                <button type="button" class="btn btn-outline btn-sm" disabled=${scripts.loading || !has('userscript.list')} onClick=${loadScripts}>
                  <${Icon} name="RefreshCw" size=${15} className=${scripts.loading ? 'spin' : ''} />刷新列表
                </button>
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('userscript.reload')} onClick=${() => scriptAction('userscript.reload', {}, '已请求重新加载脚本')}>
                  <${Icon} name="RotateCw" size=${15} />重新加载到页面
                </button>
              </div>
            </div>
            ${scripts.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${scripts.error}</span></div>`}
            ${scripts.items.length ? html`
              <div class="capture-list">
                ${scripts.items.map(script => html`
                  <div key=${script.id} class="capture-item">
                    <div class="capture-head">
                      <b>${script.name || script.id}</b>
                      <span class="badge ${script.enabled ? 'badge-ok' : 'badge-muted'}">${script.enabled ? '已启用' : '已停用'}</span>
                      <span class="badge badge-muted">${script.runAt || 'document_start'}</span>
                      <span class="mono muted text-sm">${script.id}</span>
                      <div class="capture-actions">
                        <button type="button" class="btn btn-outline btn-sm" onClick=${() => editScript(script)}>编辑</button>
                        <button type="button" class="btn btn-outline btn-sm" onClick=${() => scriptAction(script.enabled ? 'userscript.disable' : 'userscript.enable', { id: script.id }, script.enabled ? '已停用脚本' : '已启用脚本')}>${script.enabled ? '停用' : '启用'}</button>
                        <button type="button" class="btn btn-outline btn-sm" onClick=${() => confirm('删除 Userscript', `确认删除脚本「${script.name || script.id}」？`, '删除脚本', () => scriptAction('userscript.remove', { id: script.id }, '已删除脚本'))}>删除</button>
                      </div>
                    </div>
                    ${Array.isArray(script.match) && script.match.length > 0 && html`<div class="capture-meta">匹配 AppID：${script.match.join('、')} · 注入：${script.injectInto || 'page'}</div>`}
                  </div>
                `)}
              </div>
            ` : html`<div class="empty"><${Icon} name="FileCode2" size=${20} /><span>${scripts.loading ? '正在读取…' : '暂无 Userscript，可在下方新建。'}</span></div>`}
            <${ToolResult} out=${usOut} />
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name=${usForm.id ? 'Save' : 'Plus'} size=${18} />${usForm.id ? '编辑 Userscript' : '新建 Userscript'}</div>
                <div class="card-sub">${usForm.id ? '修改后保存不会改变脚本 ID、注入目标与启用状态。' : '保存后脚本默认启用，可在上方列表中停用、编辑或删除。'}</div>
              </div>
              ${usForm.id && html`<button type="button" class="btn btn-ghost btn-sm" onClick=${() => setUsForm({ id: '', name: '', source: '', match: '', runAt: 'document_start', injectInto: 'page' })}>取消编辑</button>`}
            </div>
            <div class="stack form-stack">
              <div class="form-grid">
                <label class="field"><span class="label">名称</span>
                  <input class="input" value=${usForm.name} placeholder="例如：打印 wx.callFunction" onInput=${e => setUsForm(prev => ({ ...prev, name: e.target.value }))} /></label>
                <label class="field"><span class="label">匹配 AppID（逗号/空格分隔，可选）</span>
                  <input class="input mono" value=${usForm.match} placeholder="留空表示全部小程序" onInput=${e => setUsForm(prev => ({ ...prev, match: e.target.value }))} /></label>
                ${!usForm.id && html`
                  <label class="field"><span class="label">注入目标</span>
                    <input class="input" value=${usForm.injectInto} placeholder="page" onInput=${e => setUsForm(prev => ({ ...prev, injectInto: e.target.value }))} /></label>
                `}
                <div class="field"><span class="label">运行时机</span>
                  <${Dropdown} value=${usForm.runAt} ariaLabel="运行时机" options=${[
                    { value: 'document_start', label: 'document_start' }, { value: 'document_end', label: 'document_end' }, { value: 'document_idle', label: 'document_idle' },
                  ]} onChange=${value => setUsForm(prev => ({ ...prev, runAt: value }))} />
                </div>
              </div>
              <label class="field"><span class="label">JavaScript 源码</span>
                <textarea class="code-area" rows="9" value=${usForm.source} placeholder="// 在这里粘贴 Userscript 源码" onInput=${e => setUsForm(prev => ({ ...prev, source: e.target.value }))}></textarea></label>
              <div class="actions-row">
                <button type="button" class="btn btn-primary btn-sm" disabled=${usBusy || !has(usForm.id ? 'userscript.update' : 'userscript.add')} onClick=${submitScript}>
                  <${Icon} name=${usBusy ? 'LoaderCircle' : (usForm.id ? 'Save' : 'Plus')} size=${15} className=${usBusy ? 'spin' : ''} />${usForm.id ? '保存修改' : '添加脚本'}
                </button>
              </div>
            </div>
          </section>
        </div>
      `}

      ${tab === 'wxapi' && html`
        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Radio" size=${18} />wxapi 捕获与重放</div>
              <div class="card-sub">启动小程序时自动开启 wx.request / storage / native bridge 捕获，无需手动安装；需要活动调试会话。</div>
            </div>
            <button type="button" class="btn btn-outline btn-sm" disabled=${wxList.loading || !has('wxapi.list')} onClick=${() => loadWxapi()}>
              <${Icon} name="RefreshCw" size=${15} className=${wxList.loading ? 'spin' : ''} />读取记录
            </button>
          </div>
          <div class="sub-panel">
            <div class="sub-panel-row">
              <div class="field inline-field"><span class="label">分类筛选</span>
                <${Dropdown} value=${wxCategory} ariaLabel="wxapi 分类" options=${[
                  { value: '', label: '全部' }, { value: 'request', label: 'request' }, { value: 'storage', label: 'storage' }, { value: 'bridge', label: 'bridge' },
                ]} onChange=${value => { setWxCategory(value); loadWxapi(value); }} />
              </div>
              <span class="muted text-sm">共 ${wxList.items.length} 条记录（最多显示 50 条）</span>
            </div>
          </div>
          ${wxList.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${wxList.error}</span></div>`}
          ${wxList.items.length ? html`
            <div class="capture-list">
              ${wxList.items.slice(0, 50).map((item, index) => html`
                <div key=${item.id || index} class="capture-item">
                  <div class="capture-head">
                    <span class="badge badge-info">${item.category || 'call'}</span>
                    <b class="mono">${item.api || '—'}</b>
                    <span class="muted text-sm">${formatClock(item.capturedAt)}</span>
                    <div class="capture-actions">
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('wxapi.replay')} onClick=${() => replayWx(item)}>重放</button>
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('wxapi.delete')} onClick=${() => deleteWx(item)}>删除</button>
                    </div>
                  </div>
                  <pre class="json-block compact">${prettyJSON({ args: item.args, result: item.result, error: item.error })}</pre>
                </div>
              `)}
            </div>
          ` : html`<div class="empty"><${Icon} name="Radio" size=${20} /><span>${wxList.loading ? '正在读取…' : '尚无可显示的捕获记录。'}</span></div>`}
          <${ToolResult} out=${wxOut} />
        </section>
      `}

      ${tab === 'cloud' && html`
        <section class="card">
          <div class="card-head">
            <div>
              <div class="card-title"><${Icon} name="Cloud" size=${18} />云函数捕获与重放</div>
              <div class="card-sub">启动小程序时自动安装云函数捕获，无需手动安装；查看 wx.cloud.callFunction 调用记录。</div>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-outline btn-sm" disabled=${cloudList.loading || !has('cloud_capture.list')} onClick=${loadCloud}>
                <${Icon} name="RefreshCw" size=${15} className=${cloudList.loading ? 'spin' : ''} />读取记录
              </button>
            </div>
          </div>
          ${cloudList.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${cloudList.error}</span></div>`}
          ${cloudList.items.length ? html`
            <div class="capture-list">
              ${cloudList.items.slice(0, 50).map((item, index) => html`
                <div key=${item.id || index} class="capture-item">
                  <div class="capture-head">
                    <b class="mono">${item.name || '未命名云函数'}</b>
                    <span class="muted text-sm">${formatClock(item.capturedAt)}</span>
                    <div class="capture-actions">
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('cloud_capture.replay')} onClick=${() => replayCloud(item)}>重放</button>
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('cloud_capture.delete')} onClick=${() => deleteCloud(item)}>删除</button>
                    </div>
                  </div>
                  <pre class="json-block compact">${prettyJSON({ args: item.args, result: item.result, error: item.error })}</pre>
                </div>
              `)}
            </div>
          ` : html`<div class="empty"><${Icon} name="Cloud" size=${20} /><span>${cloudList.loading ? '正在读取…' : '尚无可显示的云函数捕获记录。'}</span></div>`}
          <${ToolResult} out=${cloudOut} />
        </section>
      `}

      ${tab === 'route' && html`
        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Route" size=${18} />手动导航与跳转守卫</div>
                <div class="card-sub">route.navigate 使用 reLaunch 重新打开当前小程序到指定页面（需活动会话与已保存账号）；route.guard 阻止 MCP 导航与再次启动，同一会话内跳转不受影响。</div>
              </div>
              <div class="actions-row">
                <button type="button" class="btn btn-outline btn-sm" disabled=${routes.loading || !has('route.list')} onClick=${loadRoutes}>
                  <${Icon} name=${routes.loading ? 'LoaderCircle' : 'RefreshCw'} size=${15} className=${routes.loading ? 'spin' : ''} />刷新路由
                </button>
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('route.guard')} onClick=${() => toggleGuard(false)}>关闭守卫</button>
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('route.guard')} onClick=${() => toggleGuard(true)}>开启守卫</button>
                <span class=${'badge ' + (guardOn ? 'badge-ok' : 'badge-muted')}>跳转守卫：${guardOn ? '开启' : '关闭'}</span>
              </div>
            </div>
            <div class="form-grid">
              <label class="field"><span class="label">路由路径</span>
                <input class="input mono" list="dynRouteOptions" value=${routePath} placeholder="/pages/index/index"
                  onInput=${e => setRoutePath(e.target.value)} />
                <datalist id="dynRouteOptions">${routes.items.map((r, i) => html`<option key=${i} value=${r.path}></option>`)}</datalist>
              </label>
              <div class="field"><span class="label">导航方法</span>
                <input class="input" value="reLaunch（Linux 原生跳转）" readOnly />
              </div>
            </div>
            <div class="actions-row mt-3">
              <button type="button" class="btn btn-primary btn-sm" disabled=${busy !== '' || !has('route.navigate')} onClick=${() => routeNavigate(routePath)}>执行手动跳转</button>
              <button type="button" class="btn btn-ghost btn-sm" disabled=${!routePath} onClick=${() => copyText && copyText(routePath)}>复制路径</button>
            </div>
            <${ToolResult} out=${routeOut} />
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Map" size=${18} />路由清单</div>
                <div class="card-sub">来自 route.list 的页面路由，共 ${routes.items.length} 条；点击「跳转」按自动回退链在当前会话重新打开。</div>
              </div>
              <div class="search-box">
                <${Icon} name="Search" size=${16} />
                <input class="input" type="search" placeholder="搜索路径或分类" value=${routeFilter} onInput=${e => setRouteFilter(e.target.value)} aria-label="搜索路由" />
              </div>
            </div>
            ${routes.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${routes.error}</span></div>`}
            ${(() => {
              const keyword = (routeFilter || '').toLowerCase();
              const filtered = routes.items.filter(r => !keyword || String(r.path || '').toLowerCase().includes(keyword) || String(r.category || '').toLowerCase().includes(keyword));
              if (!filtered.length) return html`<div class="empty"><${Icon} name="Map" size=${20} /><span>${routes.loading ? '正在读取…' : (routes.items.length ? '没有匹配的路由。' : '当前未获取到路由；请确认小程序已启动并加载完成，或先还原工程源码。')}</span></div>`;
              const groups = {};
              filtered.forEach(r => {
                const text = String(r.path || '');
                const group = text.split('/').filter(Boolean).slice(0, -1).join('/') || '主包';
                (groups[group] ||= []).push(r);
              });
              return html`
                <div class="stack">
                  ${Object.keys(groups).sort().map(group => html`
                    <div key=${group}>
                      <div class="route-group-title">${group}<span class="badge badge-muted">${groups[group].length}</span></div>
                      <div class="capture-list">
                        ${groups[group].map((r, i) => html`
                          <div key=${i} class="capture-item">
                            <div class="capture-head">
                              <b class="mono">${r.path}</b>
                              <span class="badge badge-info">${r.category || '页面'}</span>
                              <div class="capture-actions">
                                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('route.navigate')} onClick=${() => routeNavigate(r.path)}>跳转</button>
                                <button type="button" class="btn btn-ghost btn-sm" onClick=${() => copyText && copyText(r.path)}>复制</button>
                              </div>
                            </div>
                          </div>
                        `)}
                      </div>
                    </div>
                  `)}
                </div>
              `;
            })()}
          </section>
        </div>
      `}

      ${tab === 'scan' && html`
        <div class="stack">
          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="ShieldAlert" size=${18} />扫描当前小程序</div>
                <div class="card-sub">默认扫描当前打开小程序的已还原源码；没有源码时会自动提交解密任务并提示原因。也可通过 -project 指定工程目录。结果只记录规则、文件与位置，不外发数据。</div>
              </div>
              <div class="actions-row">
                <button type="button" class="btn btn-outline btn-sm" disabled=${!has('scan.rules')} onClick=${() => { setRulesOpen(true); loadRules(); }}><${Icon} name="ListChecks" size=${15} />规则列表</button>
                <button type="button" class="btn btn-primary btn-sm" disabled=${scanFindings.loading || !has('scan.run')} onClick=${runScan}>
                  <${Icon} name=${scanFindings.loading ? 'LoaderCircle' : 'ShieldAlert'} size=${15} className=${scanFindings.loading ? 'spin' : ''} />扫描当前小程序
                </button>
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('scan.report')} onClick=${() => call('scanreport', 'scan.report', {}, setScanOut, () => toast('已生成扫描报告'))}>生成/打开报告</button>
              </div>
            </div>
            <${ToolResult} out=${scanOut} />
          </section>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="FileSearch" size=${18} />扫描结果</div>
                <div class="card-sub">共 ${scanFindings.items.length} 条；点击「复制原始内容」获取匹配片段。</div>
              </div>
              <button type="button" class="btn btn-ghost btn-sm" disabled=${scanFindings.loading || !has('scan.run')} onClick=${runScan}><${Icon} name="RefreshCw" size=${14} className=${scanFindings.loading ? 'spin' : ''} />重新扫描</button>
            </div>
            ${scanFindings.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${scanFindings.error}</span></div>`}
            ${scanFindings.items.length ? html`
              <div class="capture-list">
                ${scanFindings.items.map((f, i) => html`
                  <div key=${i} class="capture-item">
                    <div class="capture-head">
                      <span class=${'badge ' + (f.severity === 'high' ? 'badge-bad' : f.severity === 'medium' ? 'badge-warn' : 'badge-muted')}>${f.severity || 'info'}</span>
                      <b>${f.rule || '规则'}</b>
                      <span class="mono muted text-sm">${f.file_display || f.file || '—'}:${f.line || 1}${f.column ? ':' + f.column : ''}</span>
                      <div class="capture-actions">
                        <button type="button" class="btn btn-ghost btn-sm" onClick=${() => copyText && copyText(String(f.snippet || f.match || ''))}>复制原始内容</button>
                      </div>
                    </div>
                    ${(f.snippet || f.match) && html`<pre class="json-block compact">${f.snippet || f.match}</pre>`}
                  </div>
                `)}
              </div>
            ` : html`<div class="empty"><${Icon} name="ShieldAlert" size=${20} /><span>${scanFindings.loading ? '正在扫描…' : '没有发现匹配项，或还没有运行扫描。'}</span></div>`}
          </section>
        </div>
      `}

      ${rulesOpen && html`
        <${Modal} title="扫描规则（scan.rules）" wide onClose=${() => setRulesOpen(false)}>
          <p class="card-sub mb-3">修改后立即保存；正则不合法会被后端拒绝。规则只记录敏感信息的位置与类别，不输出原文到日志。</p>
          ${rules.error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${rules.error}</span></div>`}
          <div class="stack">
            ${rules.items.map((rule, i) => html`
              <div key=${rule.id || i} class="rule-row">
                <div class="form-grid">
                  <label class="field"><span class="label">名称</span><input class="input" data-rule-name value=${rule.name || ''} /></label>
                  <label class="field"><span class="label">正则</span><input class="input mono" data-rule-pattern value=${rule.pattern || ''} /></label>
                  <div class="field"><span class="label">严重度</span>
                    <${Dropdown} value=${rule.severity || 'info'} ariaLabel="严重度"
                      options=${[{ value: 'info', label: 'info' }, { value: 'low', label: 'low' }, { value: 'medium', label: 'medium' }, { value: 'high', label: 'high' }]}
                      onChange=${value => { rule._severity = value; }} />
                  </div>
                  <label class="check"><input type="checkbox" data-rule-enabled checked=${rule.enabled !== false} />启用</label>
                </div>
                <div class="actions-row mt-2">
                  <button type="button" class="btn btn-outline btn-sm" onClick=${e => {
                    const row = e.target.closest('.rule-row');
                    const name = row.querySelector('[data-rule-name]').value;
                    const pattern = row.querySelector('[data-rule-pattern]').value;
                    const severity = rule._severity || rule.severity || 'info';
                    const enabled = row.querySelector('[data-rule-enabled]').checked;
                    ruleAction({ action: 'update', id: rule.id, name, pattern, severity, enabled }, '规则已保存');
                  }}>保存</button>
                  <button type="button" class="btn btn-ghost btn-sm" onClick=${() => ruleAction({ action: 'remove', id: rule.id }, '规则已删除')}>删除</button>
                </div>
              </div>
            `)}
          </div>
          <div class="detail-action mt-3">
            <div class="detail-action-title"><${Icon} name="Plus" size=${16} />新增规则</div>
            <div class="form-grid">
              <label class="field"><span class="label">名称</span><input class="input" value=${ruleForm.name} onInput=${e => setRuleForm(prev => ({ ...prev, name: e.target.value }))} /></label>
              <label class="field"><span class="label">正则</span><input class="input mono" value=${ruleForm.pattern} onInput=${e => setRuleForm(prev => ({ ...prev, pattern: e.target.value }))} /></label>
              <div class="field"><span class="label">严重度</span>
                <${Dropdown} value=${ruleForm.severity} ariaLabel="新规则严重度"
                  options=${[{ value: 'info', label: 'info' }, { value: 'low', label: 'low' }, { value: 'medium', label: 'medium' }, { value: 'high', label: 'high' }]}
                  onChange=${value => setRuleForm(prev => ({ ...prev, severity: value }))} />
              </div>
            </div>
            <div class="actions-row">
              <button type="button" class="btn btn-primary btn-sm" onClick=${() => ruleAction({ action: 'add', name: ruleForm.name, pattern: ruleForm.pattern, severity: ruleForm.severity }, '规则已添加').then(() => setRuleForm({ name: '', pattern: '', severity: 'info' }))}>添加规则</button>
            </div>
          </div>
        </${Modal}>
      `}

      ${tab === 'platform' && html`
        <div class="stack">
          <div class="grid-2 even">
            <section class="card">
              <div class="card-head">
                <div>
                  <div class="card-title"><${Icon} name="SlidersHorizontal" size=${18} />平台伪装</div>
                  <div class="card-sub">android 伪装手机端；windows/off 恢复桌面端；不传值只读取状态。</div>
                </div>
              </div>
              <div class="actions-row">
                <div class="field inline-field"><span class="label">平台取值</span>
                  <${Dropdown} value=${platform} ariaLabel="平台取值" options=${[
                    { value: 'android', label: 'android（伪装手机端）' }, { value: 'windows', label: 'windows（恢复）' }, { value: 'off', label: 'off（恢复）' },
                  ]} onChange=${setPlatform} />
                </div>
                <button type="button" class="btn btn-primary btn-sm" disabled=${busy !== '' || !has('platform.spoof')} onClick=${() => call('platform', 'platform.spoof', { value: platform }, setPlatformOut)}>应用</button>
                <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('platform.spoof')} onClick=${() => call('platform', 'platform.spoof', {}, setPlatformOut)}>读取状态</button>
              </div>
              <${ToolResult} out=${platformOut} />
            </section>

            <section class="card">
              <div class="card-head">
                <div>
                  <div class="card-title"><${Icon} name="FolderSearch" size=${18} />工程扫描与 NetLog</div>
                  <div class="card-sub">需启动时传入 -project / -netlog-dir 才会加载对应工具。</div>
                </div>
              </div>
              ${has('scan.run') || has('netlog') ? html`
                <div class="stack form-stack">
                  ${has('scan.run') && html`
                    <div class="actions-row">
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== ''} onClick=${() => call('scan', 'scan.run', {}, setProjectOut)}>运行工程扫描</button>
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('scan.report')} onClick=${() => call('report', 'scan.report', {}, setProjectOut, async () => { toast('扫描报告已生成'); if (onFinished) await onFinished(); })}>生成扫描报告</button>
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== '' || !has('route.list')} onClick=${() => call('routes', 'route.list', {}, setProjectOut)}>列出页面路由</button>
                    </div>
                    <${ToolResult} out=${projectOut} />
                  `}
                  ${has('netlog') && html`
                    <div class="actions-row">
                      <button type="button" class="btn btn-outline btn-sm" disabled=${busy !== ''} onClick=${() => call('netlog', 'netlog', {}, setNetlogOut)}>汇总 NetLog</button>
                    </div>
                    <${ToolResult} out=${netlogOut} />
                  `}
                </div>
              ` : html`
                <div class="empty"><${Icon} name="FolderSearch" size=${20} /><span>当前未传 -project / -netlog-dir，工程扫描与 NetLog 工具未加载。</span></div>
              `}
            </section>
          </div>

          <section class="card">
            <div class="card-head">
              <div>
                <div class="card-title"><${Icon} name="Wrench" size=${18} />更多动态工具</div>
                <div class="card-sub">高级参数工具可在 MCP 工具页展开并输入 JSON 参数直接执行。</div>
              </div>
              <button type="button" class="btn btn-outline btn-sm" onClick=${() => navigate('tools')}>
                <${Icon} name="Wrench" size=${15} />打开 MCP 工具
              </button>
            </div>
            <p class="qr-hint">需要活动调试会话的工具包括：<span class="mono">cdp.breakpoint</span>、<span class="mono">console.eval</span>、<span class="mono">cdp_scripts</span>、<span class="mono">fetch</span>、<span class="mono">cdp_local_targets</span>、<span class="mono">cdp_connect</span>、<span class="mono">cdp_select</span>、<span class="mono">applet.act</span>、<span class="mono">applet.batch</span>、<span class="mono">applet.trace</span> 等，默认均已注册。</p>
          </section>
        </div>
      `}
    `;
  }

  function AuthGate({ onUnlock, initialError }) {
    const [value, setValue] = useState('');
    const [error, setError] = useState(initialError || '');
    const submit = e => {
      e.preventDefault();
      const key = value.trim();
      if (!key) { setError('请输入私有链接中的访问密钥'); return; }
      onUnlock(key, setError);
    };
    return html`
      <div class="auth-gate">
        <form class="auth-card" onSubmit=${submit}>
          <img class="auth-logo" src="/app_icon.jpg" alt="荧惑安全" width="56" height="56" />
          <div>
            <h1>需要访问密钥</h1>
            <p>请从工作台私有链接（终端输出的 <span class="mono">workbench-*.url</span> 文件）中复制完整链接，或粘贴 <span class="mono">#</span> 后面的访问密钥。</p>
          </div>
          ${error && html`<div class="alert"><${Icon} name="CircleAlert" size=${16} /><span>${error}</span></div>`}
          <div class="field">
            <label class="label" for="accessKey">访问密钥</label>
            <input id="accessKey" class="input mono" type="password" autocomplete="off" value=${value}
              onInput=${e => setValue(e.target.value)} placeholder="粘贴私有链接中的访问密钥" />
          </div>
          <button type="submit" class="btn btn-primary">进入工作台</button>
          <p class="text-sm muted">密钥只保存在当前站点（host:端口）的浏览器本地存储中，不会发送到其他服务器；更换端口/地址或清除站点数据后需重新输入。</p>
        </form>
      </div>
    `;
  }

  function App() {
    const [initialRoute] = useState(() => readInitialRoute());
    const [page, setPage] = useState(initialRoute.page);
    const [runtimeTab, setRuntimeTab] = useState(initialRoute.runtimeTab);
    const [dynamicTab, setDynamicTab] = useState(initialRoute.dynamicTab);
    const [sidebarOpen, setSidebarOpen] = useState(false);
    const [themePref, setThemePref] = useState(() => {
      try {
        const saved = localStorage.getItem(THEME_STORAGE);
        return saved === 'light' || saved === 'dark' || saved === 'auto' ? saved : 'auto';
      } catch (e) { return 'auto'; }
    });
    const [systemDark, setSystemDark] = useState(() => !!(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches));
    const theme = themePref === 'auto' ? (systemDark ? 'dark' : 'light') : themePref;
    const [authBlocked, setAuthBlocked] = useState(!accessKey);
    const [authError, setAuthError] = useState('');
    const [exited, setExited] = useState(false);
    const [overview, setOverview] = useState(null);
    const [overviewError, setOverviewError] = useState('');
    const [refreshing, setRefreshing] = useState(false);
    const [toasts, setToasts] = useState([]);
    const toastId = useRef(0);

    const [account, setAccount] = useState({ data: null, loading: true, error: '' });
    const [checking, setChecking] = useState(false);
    const [channels, setChannels] = useState(DEFAULT_CHANNELS);
    const [channel, setChannelState] = useState('pcmgr');
    const channelRef = useRef('pcmgr');

    const [searchSources, setSearchSources] = useState(DEFAULT_SEARCH_SOURCES);
    const [wechatAvailable, setWechatAvailable] = useState(false);
    const [home, setHome] = useState({ stats: null, recent: [] });
    const [catalog, setCatalog] = useState({ stats: null, items: [], total: 0, offset: 0, searchOffset: 0, keyword: '', source: '', mode: 'browse', loading: false, loaded: false, summary: '', note: '', error: '', rebuilding: false });
    const searchSourceTouched = useRef(false);
    const [toolsFilter, setToolsFilter] = useState('');
    const [toolGroup, setToolGroup] = useState('all');
    const [expandedTools, setExpandedTools] = useState({});
    const [savingSettings, setSavingSettings] = useState(false);
    const [mcpEnabled, setMcpEnabledState] = useState(true);
    const [zipBusy, setZipBusy] = useState(false);
    const [logsFilter, setLogsFilter] = useState('all');

    const [login, setLogin] = useState({ phase: 'idle', id: '', qrImage: '', channel: '', provider: '', nickname: '', identity: '', expiresAt: 0, ttl: 240, error: '' });
    const [clock, setClock] = useState(Date.now());
    const loginGen = useRef(0);
    const loginIdRef = useRef('');
    const loginPhaseRef = useRef('idle');
    const pollTimer = useRef(null);

    const [detail, setDetail] = useState(null);
    const [confirmDialog, setConfirmDialog] = useState(null);
    const [copyDialog, setCopyDialog] = useState(null);
    const [runtimeState, setRuntimeState] = useState({ data: null, loading: false, error: '' });
    const [environment, setEnvironment] = useState(null);
    const [runtimePreset, setRuntimePreset] = useState(null);
    const [autoKeepalive, setAutoKeepaliveState] = useState(() => {
      try { return localStorage.getItem(AUTO_KEEPALIVE_STORAGE) !== '0'; } catch (e) { return true; }
    });
    const setAutoKeepalive = value => {
      setAutoKeepaliveState(value);
      try { localStorage.setItem(AUTO_KEEPALIVE_STORAGE, value ? '1' : '0'); } catch (e) { /* ignore */ }
    };
    const confirmAction = (title, body, confirmLabel, onConfirm, danger = true) => {
      setConfirmDialog({ title, body, confirmLabel, danger, onConfirm });
    };

    const toast = (message, tone = 'ok') => {
      const id = ++toastId.current;
      setToasts(list => [...list, { id, message, tone }]);
      setTimeout(() => setToasts(list => list.filter(t => t.id !== id)), 3800);
    };
    const dismissToast = id => setToasts(list => list.filter(t => t.id !== id));

    const handleAuthError = err => {
      if (err && err.unauthorized) {
        forgetAccessKey();
        setAuthBlocked(true);
        setAuthError(err.message || '访问密钥无效或已过期。');
        return true;
      }
      return false;
    };

    useEffect(() => {
      if (!window.matchMedia) return;
      const query = window.matchMedia('(prefers-color-scheme: dark)');
      const handler = event => setSystemDark(event.matches);
      if (query.addEventListener) query.addEventListener('change', handler);
      else if (query.addListener) query.addListener(handler);
      return () => {
        if (query.removeEventListener) query.removeEventListener('change', handler);
        else if (query.removeListener) query.removeListener(handler);
      };
    }, []);

    useEffect(() => {
      document.documentElement.dataset.theme = theme;
      try { localStorage.setItem(THEME_STORAGE, themePref); } catch (e) { /* ignore */ }
    }, [theme, themePref]);

    const toggleTheme = () => setThemePref(theme === 'dark' ? 'light' : 'dark');

    const loadOverview = async () => {
      try {
        const data = await api('overview');
        setOverview(data);
        if (data && typeof data.mcp_enabled === 'boolean') setMcpEnabledState(data.mcp_enabled);
        setOverviewError('');
      } catch (err) {
        if (handleAuthError(err)) return;
        setOverviewError(err.message);
      }
    };

    const loadHome = async () => {
      const results = await Promise.allSettled([
        api('index', { action: 'stats' }),
        api('index', { action: 'browse', offset: 0, limit: 4 }),
      ]);
      if (results.some(r => r.status === 'rejected' && handleAuthError(r.reason))) return;
      setHome(prev => ({
        stats: results[0].status === 'fulfilled' ? results[0].value : prev.stats,
        recent: results[1].status === 'fulfilled' ? (results[1].value.items || []) : prev.recent,
      }));
    };

    const loadRuntime = async () => {
      setRuntimeState(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const data = await api('runtime_status', {});
        setRuntimeState({ data, loading: false, error: '' });
      } catch (err) {
        if (handleAuthError(err)) return;
        setRuntimeState(prev => ({ ...prev, loading: false, error: err.message }));
      }
    };

    const loadEnvironment = async () => {
      try {
        const data = await api('environment');
        setEnvironment(data);
      } catch (err) {
        if (handleAuthError(err)) return;
      }
    };

    const setChannel = value => {
      channelRef.current = value;
      setChannelState(value);
    };

    const loadSearchCapabilities = async () => {
      try {
        const caps = await api('search-capabilities');
        const list = ((caps && caps.sources) || []).filter(item => item && item.available !== false && item.value);
        const usable = list.length ? list : DEFAULT_SEARCH_SOURCES;
        setSearchSources(usable);
        setWechatAvailable(!!(caps && caps.wechat));
        const hasWechat = usable.some(item => item.value === 'wechat');
        const fallback = hasWechat ? 'wechat' : usable[0].value;
        setCatalog(prev => {
          if (!searchSourceTouched.current) {
            return prev.source === fallback ? prev : { ...prev, source: fallback };
          }
          if (usable.some(item => item.value === prev.source)) return prev;
          return { ...prev, source: fallback };
        });
      } catch (err) {
        if (handleAuthError(err)) return;
      }
    };

    const accountStore = useMemo(AccountView.createProfileStore, []);
    const loadAccount = async () => {
      const request = accountStore.begin();
      setAccount(prev => ({ ...prev, loading: true }));
      const [status, channelResult] = await Promise.allSettled([
        api('login_status'), api('login', { action: 'channels' }),
      ]);
      const data = await accountStore.commit(request, status.status === 'fulfilled'
        ? status.value : { error: status.reason?.message || '账号状态读取失败' });
      if (!data) return;
      setAccount({ data, loading: false, error: data.error });
      if (status.status === 'rejected') return handleAuthError(status.reason);
      if (channelResult.status === 'rejected' && handleAuthError(channelResult.reason)) return;
      const list = AccountView.channels(channelResult.value?.channels);
      setChannels(list.length ? list : DEFAULT_CHANNELS);
      await loadSearchCapabilities();
    };

    const loadCatalogBrowse = async (offset, statsToo = false) => {
      setCatalog(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const requests = [api('index', { action: 'browse', offset, limit: PAGE_SIZE })];
        if (statsToo || !catalog.stats) requests.push(api('index', { action: 'stats' }));
        const results = await Promise.all(requests);
        const data = results[0];
        const items = data.items || [];
        const total = Number(data.total ?? items.length);
        setCatalog(prev => ({
          ...prev,
          stats: results[1] || prev.stats,
          items, total, offset, mode: 'browse', loading: false, loaded: true,
          summary: `本机索引 · 共 ${total} 个小程序`,
          note: '',
          error: '',
        }));
      } catch (err) {
        if (handleAuthError(err)) return;
        setCatalog(prev => ({ ...prev, loading: false, loaded: true, error: err.message, summary: '读取本机索引失败' }));
      }
    };

    const loadCatalog = (offset = 0) => {
      if (!catalog.loaded) loadCatalogBrowse(offset, true);
    };

    const runSearch = async (start = 0) => {
      const keyword = catalog.keyword.trim();
      const source = catalog.source || (wechatAvailable ? 'wechat' : 'yyb');
      if (!keyword) { await loadCatalogBrowse(start, false); return; }
      setCatalog(prev => ({ ...prev, loading: true, error: '' }));
      try {
        const result = await api('search_mini_programs', { keyword, source, limit: 50 });
        const items = result.items || [];
        const total = Number(result.total ?? result.hits ?? items.length);
        const label = { yyb: '应用宝', wechat: '微信', offline: '离线' }[source] || source;
        const flags = [
          result.cached ? '来自缓存' : '',
          result.truncated ? '最多展示 50 条' : '',
        ].filter(Boolean);
        setCatalog(prev => ({
          ...prev,
          items, total, offset: 0, searchOffset: 0, mode: 'search', loading: false, loaded: true,
          summary: `${label} · ${total} 条${flags.length ? ' · ' + flags.join(' · ') : ''}`,
          note: result.note || '',
          error: '',
        }));
      } catch (err) {
        if (handleAuthError(err)) return;
        setCatalog(prev => ({ ...prev, loading: false, error: err.message, items: [], total: 0, mode: 'search', summary: '搜索失败' }));
        toast(err.message, 'error');
      }
    };

    const rebuildIndex = async () => {
      setCatalog(prev => ({ ...prev, rebuilding: true }));
      try {
        const result = await api('index', { action: 'rebuild' });
        toast(`索引已更新，共 ${result.app_count ?? 0} 个小程序`);
        await loadCatalogBrowse(0, true);
        await loadHome();
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally {
        setCatalog(prev => ({ ...prev, rebuilding: false }));
      }
    };

    const toggleTool = async tool => {
      if (!overview || savingSettings) return;
      const disabled = new Set(overview.tools.filter(t => !t.enabled).map(t => t.name));
      if (tool.enabled) disabled.add(tool.name); else disabled.delete(tool.name);
      setSavingSettings(true);
      try {
        await api('settings', { disabled: Array.from(disabled) });
        toast(tool.enabled ? `已停用 ${tool.name}` : `已启用 ${tool.name}`);
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setSavingSettings(false); }
    };

    const bulkTools = async (enabled, names) => {
      if (!overview || savingSettings) return;
      const target = Array.isArray(names) ? names : overview.tools.map(t => t.name);
      if (!target.length) return;
      const disabled = new Set(overview.tools.filter(t => !t.enabled).map(t => t.name));
      for (const name of target) {
        if (enabled) disabled.delete(name); else disabled.add(name);
      }
      setSavingSettings(true);
      try {
        await api('settings', { disabled: Array.from(disabled) });
        toast(enabled ? `已启用 ${target.length} 个工具` : `已停用 ${target.length} 个工具`);
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setSavingSettings(false); }
    };

    const toggleMCP = async enabled => {
      if (savingSettings) return;
      setSavingSettings(true);
      try {
        const result = await api('mcp-enabled', { enabled });
        setMcpEnabledState(result && typeof result.enabled === 'boolean' ? result.enabled : enabled);
        toast(enabled ? '已开启 MCP 调用（总开关）' : '已关闭 MCP 调用（总开关）');
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setSavingSettings(false); }
    };

    const checkAccount = async () => {
      if (checking) return;
      setChecking(true);
      try {
        const result = await api('login', { action: 'keepalive' });
        toast(result.online === false ? '账号检查完成：当前账号离线' : '账号检查完成', result.online === false ? 'info' : 'ok');
        await loadAccount();
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setChecking(false); }
    };

    const selectAccount = async acc => {
      try {
        await api('login', { action: 'select', account: acc.id || acc.openid || acc.identity });
        toast(`已切换到 ${acc.nickname || providerLabel(acc.provider)}`);
        await loadAccount();
        await loadOverview();
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      }
    };

    const requestDeleteAccount = acc => {
      setConfirmDialog({
        title: '删除本机账号',
        body: `确定删除账号「${acc.nickname || acc.id || acc.identity || '未命名账号'}」吗？该操作只移除本机保存的登录记录。`,
        confirmLabel: '删除账号',
        danger: true,
        onConfirm: async () => {
          await api('login', { action: 'delete', account: acc.id || acc.openid || acc.identity });
          toast('已删除账号');
          await loadAccount();
          await loadOverview();
        },
      });
    };

    const clearPoll = () => {
      if (pollTimer.current) { clearTimeout(pollTimer.current); pollTimer.current = null; }
    };

    const applyLoginResult = (result, gen) => {
      if (gen !== loginGen.current) return null;
      const phase = result.state || 'pending';
      const expiresAt = result.expires_at ? Date.parse(result.expires_at) : (result.expires_in ? Date.now() + Number(result.expires_in) * 1000 : 0);
      const qr = safeQRImage(result);
      const id = result.login_id || loginIdRef.current;
      loginPhaseRef.current = phase;
      loginIdRef.current = PENDING_PHASES.includes(phase) ? id : '';
      setLogin(prev => ({
        phase,
        id: id || prev.id,
        qrImage: PENDING_PHASES.includes(phase) ? (qr || prev.qrImage) : '',
        channel: result.channel || prev.channel || channelRef.current,
        provider: result.provider || prev.provider || '',
        nickname: result.nickname || prev.nickname || '',
        identity: result.identity || prev.identity || '',
        expiresAt: expiresAt || prev.expiresAt || 0,
        ttl: Number(result.expires_in || prev.ttl || 240),
        error: phase === 'failed' ? (result.error || result.hint || '登录失败，未保存新会话。') : '',
      }));
      return { phase, id };
    };

    const pollLogin = async (id, gen) => {
      if (gen !== loginGen.current || !id) return;
      try {
        const result = await api('login', { action: 'status', login_id: id });
        if (gen !== loginGen.current) return;
        const applied = applyLoginResult(result, gen);
        if (!applied) return;
        if (PENDING_PHASES.includes(applied.phase) && applied.phase !== 'starting') {
          schedulePoll(id, gen, applied.phase);
        } else if (applied.phase === 'saved') {
          clearPoll();
          loginGen.current += 1;
          toast('登录成功，账号已保存到本机');
          await loadAccount();
          await loadOverview();
        } else if (applied.phase === 'failed') {
          clearPoll();
        }
      } catch (err) {
        if (gen !== loginGen.current) return;
        clearPoll();
        if (handleAuthError(err)) return;
        loginPhaseRef.current = 'failed';
        loginIdRef.current = '';
        setLogin(prev => ({ ...prev, phase: 'failed', error: err.message }));
      }
    };

    const schedulePoll = (id, gen, phase) => {
      clearPoll();
      const delay = phase === 'scanned' ? 1500 : 2000;
      pollTimer.current = setTimeout(() => pollLogin(id, gen), delay);
    };

    const startLogin = async () => {
      const gen = ++loginGen.current;
      clearPoll();
      const oldId = loginIdRef.current;
      if (oldId && PENDING_PHASES.includes(loginPhaseRef.current)) {
        try { await api('login', { action: 'cancel', login_id: oldId }); } catch (err) { /* best effort */ }
        if (gen !== loginGen.current) return;
      }
      loginIdRef.current = '';
      loginPhaseRef.current = 'starting';
      setLogin(prev => ({ ...prev, phase: 'starting', id: '', qrImage: '', expiresAt: 0, ttl: 240, error: '', channel: channelRef.current }));
      try {
        const result = await api('login', { action: 'start', channel: channelRef.current, timeout_seconds: 300 });
        if (gen !== loginGen.current) return;
        const applied = applyLoginResult(result, gen);
        if (!applied) return;
        if (applied.phase === 'pending' || applied.phase === 'scanned') {
          loginIdRef.current = applied.id || '';
          schedulePoll(applied.id, gen, applied.phase);
        } else if (applied.phase === 'failed') {
          toast(result.error || result.hint || '二维码生成失败', 'error');
        }
        await loadOverview();
      } catch (err) {
        if (gen !== loginGen.current) return;
        if (handleAuthError(err)) return;
        loginPhaseRef.current = 'failed';
        loginIdRef.current = '';
        setLogin(prev => ({ ...prev, phase: 'failed', error: err.message }));
        toast(err.message, 'error');
      }
    };

    const cancelLogin = async () => {
      const id = loginIdRef.current || login.id;
      loginGen.current += 1;
      clearPoll();
      loginPhaseRef.current = 'cancelled';
      loginIdRef.current = '';
      if (id) {
        try { await api('login', { action: 'cancel', login_id: id }); } catch (err) { if (!handleAuthError(err)) { /* already finished */ } }
      }
      setLogin(prev => ({ ...prev, phase: 'cancelled', id: '', qrImage: '', error: '' }));
      loadOverview();
    };

    const changeChannel = value => {
      if (value === channelRef.current) return;
      setChannel(value);
      if (PENDING_PHASES.includes(loginPhaseRef.current)) startLogin();
    };

    useEffect(() => {
      if (!(login.phase === 'pending' || login.phase === 'scanned') || !login.expiresAt) return;
      const timer = setInterval(() => setClock(Date.now()), 500);
      return () => clearInterval(timer);
    }, [login.phase, login.expiresAt]);

    useEffect(() => {
      if ((login.phase === 'pending' || login.phase === 'scanned') && login.expiresAt && clock >= login.expiresAt) {
        clearPoll();
        loginGen.current += 1;
        loginPhaseRef.current = 'expired';
        loginIdRef.current = '';
        setLogin(prev => ({ ...prev, phase: 'expired', qrImage: '', error: '' }));
      }
    }, [clock, login.phase, login.expiresAt]);

    useEffect(() => () => { clearPoll(); }, []);

    const copyText = async text => {
      try {
        if (navigator.clipboard && window.isSecureContext) {
          await navigator.clipboard.writeText(text);
          return true;
        }
      } catch (err) { /* fall through */ }
      setCopyDialog({ title: '手动复制', text });
      return false;
    };

    const copyConfig = async kind => {
      try {
        const data = await api(kind + '-config');
        const text = JSON.stringify(data, null, 2);
        const copied = await copyText(text);
        if (copied) toast('配置已复制');
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      }
    };

    const openDetail = async (app, online) => {
      setDetail({ title: app.name || '小程序详情', loading: true, data: null, app, online, error: '' });
      try {
        let result;
        if (online) result = await api('get_app_detail', { appid: app.appid });
        else {
          const found = await api('index', { action: 'browse', appid: app.appid, limit: 1 });
          result = (found.items || [])[0];
        }
        if (!result) throw new Error('本机索引中已无此记录，请重建索引。');
        setDetail({ title: app.name || '小程序详情', loading: false, data: result, app, online, error: '' });
      } catch (err) {
        if (handleAuthError(err)) { setDetail(null); return; }
        setDetail(prev => ({ ...prev, loading: false, error: err.message }));
      }
    };

    const exportLogs = async () => {
      try {
        const fresh = await api('overview');
        setOverview(fresh);
        const data = {
          time: new Date().toISOString(),
          app: 'WMPF 小程序工作台 (Linux)',
          origin: window.location.origin,
          tools: ((fresh && fresh.tools) || []).map(t => ({ name: t.name, enabled: t.enabled })),
          log: (fresh && fresh.log) || [],
        };
        const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' });
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = 'wmpf-diagnostics.json';
        a.click();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
        toast('诊断文件已导出');
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      }
    };

    const exportDiagnosticsZip = async () => {
      setZipBusy(true);
      try {
        const response = await fetch('/api/diagnostics-zip', {
          method: 'POST',
          headers: { Authorization: 'Bearer ' + accessKey },
        });
        if (response.status === 401) {
          forgetAccessKey();
          setAuthBlocked(true);
          setAuthError('访问密钥无效或已过期，请重新打开私有链接。');
          return;
        }
        if (!response.ok) throw new Error('诊断 ZIP 生成失败（HTTP ' + response.status + '）');
        const ctype = response.headers.get('Content-Type') || '';
        if (!ctype.includes('application/zip') && !ctype.includes('application/octet-stream')) {
          throw new Error('工作台返回的不是 ZIP 文件。');
        }
        const blob = await response.blob();
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = 'wmpf-diagnostics.zip';
        document.body.appendChild(a);
        a.click();
        a.remove();
        setTimeout(() => URL.revokeObjectURL(url), 1000);
        toast('诊断 ZIP 已导出');
      } catch (err) {
        if (!handleAuthError(err)) toast(err.message, 'error');
      } finally { setZipBusy(false); }
    };

    const clearLogs = () => {
      setConfirmDialog({
        title: '清空运行日志',
        body: '仅清空当前工作台的日志视图，不影响账号、工具设置和导出文件。确认清空？',
        confirmLabel: '清空日志',
        danger: true,
        onConfirm: async () => {
          await api('clear-log');
          await loadOverview();
          toast('运行日志已清空');
        },
      });
    };

    const quitWorkbench = () => {
      setConfirmDialog({
        title: '退出工作台',
        body: '退出后本次工作台的 HTTP 连接将断开，需要重新启动服务。确认退出？',
        confirmLabel: '退出工作台',
        danger: true,
        onConfirm: async () => {
          clearPoll();
          try { await api('quit'); } catch (err) { /* connection may close */ }
          setExited(true);
        },
      });
    };

    const loadAll = async () => {
      await Promise.allSettled([loadOverview(), loadAccount(), loadHome(), loadEnvironment()]);
      await loadRuntime();
      if (catalog.loaded) await loadCatalogBrowse(catalog.mode === 'search' ? 0 : catalog.offset, false);
    };

    const unlock = async (key, setError) => {
      rememberAccessKey(key);
      setAuthError('');
      setAuthBlocked(false);
      await loadAll();
      if (!overview) { /* loadAll handled errors */ }
    };

    useEffect(() => {
      if (!accessKey || authBlocked || exited) return;
      if (!overview) loadAll();
      const timer = setInterval(async () => {
        if (autoKeepalive) {
          try { await api('login', { action: 'keepalive' }); } catch (err) { if (handleAuthError(err)) return; }
        }
        await loadAccount();
      }, 300000);
      return () => clearInterval(timer);
    }, [accessKey, authBlocked, exited, autoKeepalive]);

    const syncRoute = (nextPage, nextRuntimeTab, nextDynamicTab) => {
      try { history.replaceState(null, '', routeURL(nextPage, nextRuntimeTab, nextDynamicTab)); } catch (e) { /* ignore */ }
    };

    const navigate = next => {
      setPage(next);
      setSidebarOpen(false);
      syncRoute(next, runtimeTab, dynamicTab);
      if (next === 'home') { loadHome(); loadOverview(); loadAccount(); loadEnvironment(); loadRuntime(); }
      else if (next === 'account') { loadAccount(); loadOverview(); }
      else if (next === 'catalog') { loadCatalog(0); loadOverview(); }
      else if (next === 'runtime') { loadOverview().then(loadRuntime); loadEnvironment(); }
      else if (next === 'dynamic') { loadOverview(); }
      else if (next === 'tools') { loadOverview(); }
      else if (next === 'logs') { loadOverview(); }
      else if (next === 'about') { loadOverview(); }
    };

    const changeRuntimeTab = tab => {
      setRuntimeTab(tab);
      syncRoute('runtime', tab, dynamicTab);
    };

    const changeDynamicTab = tab => {
      setDynamicTab(tab);
      syncRoute('dynamic', runtimeTab, tab);
    };

    const openInRuntime = app => {
      setRuntimePreset({ appid: app.appid || '', name: app.appid ? '' : (app.name || '') });
      setRuntimeTab('launch');
      setPage('runtime');
      setSidebarOpen(false);
      syncRoute('runtime', 'launch', dynamicTab);
      loadOverview().then(loadRuntime);
      loadEnvironment();
    };

    const refreshCurrent = async () => {
      if (refreshing) return;
      setRefreshing(true);
      try {
        if (page === 'home') await Promise.allSettled([loadOverview(), loadAccount(), loadHome(), loadEnvironment(), loadRuntime()]);
        else if (page === 'account') await Promise.allSettled([loadAccount(), loadOverview()]);
        else if (page === 'catalog') {
          await Promise.allSettled([loadOverview(), catalog.mode === 'search' ? runSearch(0) : loadCatalogBrowse(catalog.offset, true)]);
        } else if (page === 'runtime') await Promise.allSettled([loadOverview(), loadRuntime(), loadEnvironment()]);
        else await loadOverview();
      } finally { setRefreshing(false); }
    };

    const remaining = login.expiresAt ? Math.max(0, Math.ceil((login.expiresAt - clock) / 1000)) : 0;

    if (exited) {
      return html`
        <div class="exited">
          <div class="card">
            <img class="auth-logo" src="/app_icon.jpg" alt="荧惑安全" width="56" height="56" />
            <h2>工作台已退出</h2>
            <p class="muted">可以关闭此标签页；需要时重新启动 <span class="mono">wmpf-mcp -gui</span>。</p>
          </div>
        </div>
      `;
    }

    if (authBlocked) {
      return html`<${AuthGate} onUnlock=${unlock} initialError=${authError} />`;
    }

    const detailFinished = async () => {
      const jobs = [loadOverview(), loadHome(), loadRuntime()];
      if (catalog.loaded) jobs.push(catalog.mode === 'search' ? runSearch(0) : loadCatalogBrowse(catalog.offset, true));
      await Promise.allSettled(jobs);
    };

    const toolList = (overview && overview.tools) || [];
    const toolNames = toolList.map(t => t.name);
    const pageView = (() => {
      if (page === 'home') return html`<${HomePage} account=${account} accountLoading=${account.loading} checking=${checking} home=${home}
        overview=${overview} runtime=${runtimeState} environment=${environment}
        onRefresh=${refreshCurrent} onCheckAccount=${checkAccount} navigate=${navigate} onCopyConfig=${copyConfig} onOpenDetail=${openDetail} onRebuild=${rebuildIndex}
        toast=${toast} handleAuthError=${handleAuthError} />`;
      if (page === 'account') return html`<${AccountPage} account=${account} accountLoading=${account.loading} checking=${checking}
        channels=${channels} channel=${channel} onChannelChange=${changeChannel} login=${login} remaining=${remaining}
        onStartLogin=${startLogin} onCancelLogin=${cancelLogin} onCheckAccount=${checkAccount}
        onSelectAccount=${selectAccount} onDeleteAccount=${requestDeleteAccount} onRefreshAccount=${loadAccount} onOpenChannels=${loadAccount}
        autoKeepalive=${autoKeepalive} onToggleAutoKeepalive=${setAutoKeepalive} />`;
      if (page === 'catalog') return html`<${CatalogPage} state=${catalog} sources=${searchSources} wechatAvailable=${wechatAvailable}
        onSearch=${runSearch} onSourceChange=${source => { searchSourceTouched.current = true; setCatalog(prev => ({ ...prev, source })); }}
        onKeywordChange=${value => setCatalog(prev => ({ ...prev, keyword: value }))}
        onBrowse=${offset => loadCatalogBrowse(offset, false)} onRebuild=${rebuildIndex}
        onOpenDetail=${openDetail} onDebug=${openInRuntime}
        searchOffset=${catalog.searchOffset || 0} onSearchPage=${offset => setCatalog(prev => ({ ...prev, searchOffset: offset }))}
        toast=${toast} handleAuthError=${handleAuthError} onFinished=${detailFinished}
        onReset=${() => { setCatalog(prev => ({ ...prev, keyword: '' })); loadCatalogBrowse(0, false); }} />`;
      if (page === 'runtime') return html`<${RuntimePage} runtime=${runtimeState} environment=${environment} toolNames=${toolNames}
        toast=${toast} handleAuthError=${handleAuthError}
        onRefreshRuntime=${loadRuntime} onFinished=${detailFinished} navigate=${navigate} preset=${runtimePreset}
        tab=${runtimeTab} onTabChange=${changeRuntimeTab} confirm=${confirmAction} copyText=${copyText} />`;
      if (page === 'dynamic') return html`<${DynamicPage} toolNames=${toolNames} toast=${toast} handleAuthError=${handleAuthError}
        confirm=${confirmAction} onFinished=${detailFinished} navigate=${navigate} copyText=${copyText}
        tab=${dynamicTab} onTabChange=${changeDynamicTab} />`;
      if (page === 'tools') return html`<${ToolsPage} overview=${overview} toolsFilter=${toolsFilter} setToolsFilter=${setToolsFilter}
        toolGroup=${toolGroup} setToolGroup=${setToolGroup} expanded=${expandedTools}
        toggleExpanded=${name => setExpandedTools(prev => ({ ...prev, [name]: !prev[name] }))}
        savingSettings=${savingSettings} onToggleTool=${toggleTool} onBulkTools=${bulkTools}
        mcpEnabled=${mcpEnabled} onToggleMCP=${toggleMCP}
        toast=${toast} handleAuthError=${handleAuthError} onFinished=${loadOverview} />`;
      if (page === 'logs') return html`<${LogsPage} overview=${overview} filter=${logsFilter} setFilter=${setLogsFilter} onExport=${exportLogs} onClear=${clearLogs} />`;
      return html`<${AboutPage} themePref=${themePref} setThemePref=${setThemePref} onExport=${exportLogs}
        onExportZip=${exportDiagnosticsZip} zipBusy=${zipBusy} onRefresh=${refreshCurrent} />`;
    })();

    return html`
      <div class="app">
        <${Sidebar} page=${page} navigate=${navigate} overview=${overview} account=${account} theme=${theme}
          toggleTheme=${toggleTheme} open=${sidebarOpen} close=${() => setSidebarOpen(false)} onQuit=${quitWorkbench} />
        <div class="main">
          <${Topbar} page=${page} onRefresh=${refreshCurrent} refreshing=${refreshing} onMenu=${() => setSidebarOpen(true)} onQuit=${quitWorkbench} />
          <main class="content">
            ${overviewError && html`
              <div class="alert"><${Icon} name="WifiOff" size=${17} /><span>${overviewError}</span></div>
            `}
            ${pageView}
            <div class="foot-note">WMPF Workbench · Linux · 开发者 Huo · 公众号 荧惑安全 · 非官方研究工具，与腾讯、微信、应用宝无关联</div>
          </main>
        </div>
      </div>

      ${detail && html`
        <${DetailModal} detail=${detail} onClose=${() => setDetail(null)} toast=${toast}
          handleAuthError=${handleAuthError} onFinished=${detailFinished} onDebug=${openInRuntime} />
      `}

      ${confirmDialog && html`
        <${Modal} title=${confirmDialog.title} onClose=${() => setConfirmDialog(null)}
          footer=${html`
            <button type="button" class="btn btn-ghost" onClick=${() => setConfirmDialog(null)}>取消</button>
            <button type="button" class=${'btn ' + (confirmDialog.danger ? 'btn-danger' : 'btn-primary')}
              onClick=${async () => {
                const dialog = confirmDialog;
                setConfirmDialog(null);
                try { await dialog.onConfirm(); } catch (err) { if (!handleAuthError(err)) toast(err.message, 'error'); }
              }}>${confirmDialog.confirmLabel || '确认'}</button>
          `}>
          <p>${confirmDialog.body}</p>
        </${Modal}>
      `}

      ${copyDialog && html`
        <${Modal} title=${copyDialog.title} onClose=${() => setCopyDialog(null)}
          footer=${html`<button type="button" class="btn btn-outline" onClick=${() => setCopyDialog(null)}>关闭</button>`}>
          <p class="muted text-sm">浏览器未授予剪贴板权限，请手动复制以下内容：</p>
          <textarea class="copy-area" readOnly value=${copyDialog.text} onFocus=${e => e.target.select()}></textarea>
        </${Modal}>
      `}

      <${ToastStack} toasts=${toasts} dismiss=${dismissToast} />
    `;
  }

  const root = document.getElementById('app');
  render(html`<${App} />`, root);
})();
