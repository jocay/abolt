(() => {
  'use strict';

  const $ = id => document.getElementById(id);
  const binary = '/data/adb/modules/abolt/bin/abolt';
  const fixed = new Map([
    ['health', 'health'],
    ['mcp-status', 'mcp-status'],
    ['web-status', 'web-token status'],
    ['idle-off', 'unattended off'],
    ['black-on', 'startup-black on'],
    ['black-off', 'startup-black off'],
    ['strict', 'lock-policy strict'],
    ['swipe', 'lock-policy swipe'],
    ['pair', 'pair'],
    ['unpair', 'unpair'],
    ['web-generate', 'web-token generate'],
    ['web-off', 'web-token off'],
    ['mcp-token', 'mcp-token'],
    ['mcp-revoke', 'mcp-revoke'],
    ['restart', 'web-restart'],
    ['restore', 'panel-restore'],
    ['doctor', 'doctor'],
    ['rotate', 'logs rotate']
  ]);
  const credentials = new Map([
    ['pair', '一次性配对码'],
    ['web-generate', '网页固定密码'],
    ['mcp-token', 'MCP 令牌']
  ]);
  const timeouts = new Set([60, 180, 300, 600]);
  const logSources = new Set(['all', 'bridge', 'agent', 'panel']);
  const logLines = new Set([50, 120, 300]);
  const octet = '(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])';
  const localIPv4 = new RegExp('^(?:(?:10|127)\\.' + octet +
    '|172\\.(?:1[6-9]|2[0-9]|3[01])|192\\.168)\\.' + octet + '\\.' + octet + '$');
  let addresses = new Set();

  function selectedNumber(id, choices, min, max) {
    const raw = $(id).value;
    const n = Number(raw);
    if (!/^[1-9][0-9]{0,3}$/.test(raw) || !Number.isInteger(n) ||
        n < min || n > max || !choices.has(n)) {
      throw new Error('数值选项无效');
    }
    return n;
  }

  // 仅这三个子命令包含可选参数。所有参数在进入命令行前重新校验。
  function command(id) {
    if (id === 'addresses') return 'ip -o -4 addr show';
    let args = fixed.get(id);
    if (id === 'change-address') {
      const ip = $('address').value;
      if (!localIPv4.test(ip) || !addresses.has(ip)) throw new Error('地址无效，请刷新');
      args = 'listen ' + ip;
    } else if (id === 'idle-on') {
      args = 'unattended on ' + selectedNumber('timeout', timeouts, 30, 1800);
    } else if (id === 'logs') {
      const target = $('target').value;
      if (!logSources.has(target)) throw new Error('日志源无效');
      args = 'logs ' + target + ' ' + selectedNumber('lines', logLines, 1, 500);
    }
    if (!args) throw new Error('命令不受支持');
    return binary + ' ' + args;
  }

  const hasBridge = () => window.ksu && typeof window.ksu.exec === 'function';
  const callbackPrefix = 'aboltCallback' + Date.now() + '_';
  let sequence = 0;

  function execute(id) {
    return new Promise((resolve, reject) => {
      if (!hasBridge()) throw new Error('请在 KernelSU Next 中打开');
      const cmd = command(id);
      const cb = callbackPrefix + (++sequence);
      const timer = setTimeout(() => {
        delete window[cb];
        reject(new Error('等待超时，请刷新确认状态'));
      }, 45000);

      window[cb] = (errno, stdout, stderr) => {
        clearTimeout(timer);
        delete window[cb];
        if (errno === 0 || errno === '0') {
          resolve(String(stdout || '').trim());
          return;
        }
        // 凭据命令的两路输出都不能进入公共提示栏。
        const detail = credentials.has(id) ? '' : String(stderr || '').trim().slice(0, 100);
        const code = Number.isInteger(errno) ? '退出码 ' + errno : '未返回有效退出码';
        reject(new Error(detail || code));
      };
      try {
        window.ksu.exec(cmd, '{}', cb);
      } catch (error) {
        clearTimeout(timer);
        delete window[cb];
        reject(new Error('无法调用 KernelSU Next'));
      }
    });
  }

  function show(id, value, tone = '') {
    const node = $(id);
    node.textContent = value == null || value === '' ? '—' : value;
    node.dataset.tone = tone;
  }

  let noticeTimer;
  function notify(message, tone) {
    clearTimeout(noticeTimer);
    show('notice', message, tone);
    $('notice').hidden = false;
    if (tone) noticeTimer = setTimeout(() => { $('notice').hidden = true; }, tone === 'ok' ? 4000 : 8000);
  }

  function metric(id, value, unit, divisor = 1) {
    if (!Number.isFinite(value)) return show(id, null);
    show(id, Math.round(value / divisor * 10) / 10);
    const suffix = document.createElement('small');
    suffix.textContent = ' ' + unit;
    $(id).appendChild(suffix);
  }

  function logSize(logs) {
    const sizes = [logs.bridge_bytes, logs.agent_bytes, logs.panel_bytes];
    if (!sizes.every(Number.isFinite)) return show('log-size', null);
    const bytes = sizes.reduce((sum, n) => sum + n, 0);
    const units = ['B', 'KB', 'MB', 'GB'];
    let i = 0;
    while (i < units.length - 1 && bytes >= Math.pow(1024, i + 1)) i++;
    metric('log-size', bytes, units[i], Math.pow(1024, i));
  }

  const reasons = new Map([
    ['bfu_locked', '开机后需首次解锁'],
    ['wrong_user', '请切回主用户'],
    ['device_locked', '设备已锁定'],
    ['keyguard_locked', '请解除锁屏'],
    ['device_asleep', '设备休眠中'],
    ['display_unavailable', '虚拟屏不可用'],
    ['display_inactive', '虚拟屏未激活']
  ]);

  function workspace(name, screen, reachable) {
    show(name + '-mode', screen.capture_mode);
    show(name + '-app', screen.visible_top_activity === null ? '暂无应用' : screen.visible_top_activity);
    const id = name + '-access';
    if (reachable === false) return show(id, '桥接离线', 'warn');
    if (screen.actionable === true) return show(id, '可操作', 'ok');
    if (screen.actionable !== false) return show(id, '未知');
    const reason = screen.unavailable_reason;
    show(id, '阻塞 · ' + (reasons.get(reason) || reason || '原因未知'), 'warn');
  }

  function pressed(id, state) {
    $(id).setAttribute('aria-pressed', String(state));
  }

  function renderHealth(data) {
    const system = data.system || {};
    const processes = data.processes || {};
    const supervisor = data.supervisor || {};
    const bridge = data.bridge || {};
    const screens = bridge.workspaces || {};
    const idle = bridge.unattended || {};
    const online = data.bridge_reachable;
    const version = (data.module || {}).version;
    show('version', typeof version === 'string' && version !== 'unknown' ? version.replace(/^v?/, 'v') : null);
    if (online === true) show('bridge', '桥接在线', 'ok');
    else if (online === false) show('bridge', '桥接离线', 'error');
    else show('bridge', '桥接未知');
    show('listen', data.listen);
    metric('temperature', system.battery_temp_c, '°C');
    metric('battery', system.battery_level, '%');
    metric('bridge-memory', processes.bridge_rss_kb, 'MB', 1024);
    metric('agent-memory', processes.agent_rss_kb, 'MB', 1024);
    metric('recoveries', supervisor.panel_recoveries, '次');
    metric('bridge-restarts', supervisor.bridge_restarts, '次');
    metric('web-restarts', supervisor.web_restarts, '次');
    logSize(data.logs || {});
    for (const name of ['human', 'ai']) workspace(name, screens[name] || {}, online);

    const seconds = idle.idle_timeout_sec;
    const timeout = Number.isInteger(seconds) ? ' · 空闲 ' + seconds + ' 秒' : '';
    if (timeouts.has(seconds)) $('timeout').value = String(seconds);
    const state = idle.enabled === true ? '已开启' : idle.enabled === false ? '已关闭' : '未知';
    show('unattended', state + timeout, idle.enabled ? 'ok' : '');
    pressed('idle-on', idle.enabled === true);
    pressed('idle-off', idle.enabled === false);
    const black = data.startup_black;
    show('startup-black', black === 'on' ? '已开启' : black === 'off' ? '已关闭' : '未知', black === 'on' ? 'ok' : '');
    pressed('black-on', black === 'on');
    pressed('black-off', black === 'off');
    show('policy', data.lock_policy);
    pressed('strict', data.lock_policy === 'strict');
    pressed('swipe', data.lock_policy === 'swipe');
  }

  function parseAddresses(text) {
    const list = new Set();
    for (const line of text.split(/\r?\n/)) {
      const match = line.match(/^\s*\d+:\s+\S+\s+inet\s+([0-9.]+)\/\d+(?:\s|$)/);
      if (!match || !localIPv4.test(match[1])) continue;
      const ip = match[1];
      if (!ip.startsWith('127.') || ip === '127.0.0.1') list.add(ip);
    }
    return list;
  }

  function renderAddresses(list, current) {
    addresses = list || new Set();
    const select = $('address');
    select.textContent = '';
    if (!addresses.size || (current && !addresses.has(current))) {
      const hint = !addresses.size ? '暂无可用地址' : '当前地址未分配';
      const option = new Option(hint, '');
      option.disabled = true;
      select.add(option);
    }
    for (const ip of addresses) select.add(new Option(ip, ip));
    if (addresses.has(current)) select.value = current;
    else if (current || !addresses.size) select.value = '';
    else if (addresses.has('127.0.0.1')) select.value = '127.0.0.1';
  }

  function parseAccess(text, pattern) {
    const match = text.match(pattern);
    if (!match) throw new Error('无法解析启用状态');
    return match[1] === 'true';
  }

  function parseMcp(text) {
    const enabled = parseAccess(text, /^MCP enabled:\s*(true|false)\s*$/m);
    const match = text.match(/^Workspace:\s*ai \((\w+)\),\s*human \((\w+)\)\s*$/m);
    const modes = new Map([['managed', '托管'], ['manual', '手动'], ['switching', '交接中']]);
    const owners = match && 'human · ' + (modes.get(match[2]) || match[2]) +
      '  /  ai · ' + (modes.get(match[1]) || match[1]);
    return { enabled, owners };
  }

  function renderAccess(id, enabled) {
    show(id, enabled == null ? '未知' : enabled ? '已启用' : '未启用', enabled ? 'ok' : '');
  }

  // 独立处理各项读取失败，避免网页服务不可用时丢失设备和网络信息。
  function refresh(message) {
    const failed = [];
    function read(id, label, parse) {
      return execute(id).then(parse).catch(() => {
        failed.push(label);
        return null;
      });
    }
    return Promise.all([
      read('health', '设备状态', text => {
        const data = JSON.parse(text);
        if (!data || typeof data.bridge_reachable !== 'boolean') throw new Error('状态无效');
        return data;
      }),
      read('mcp-status', 'MCP', parseMcp),
      read('web-status', '固定密码', text => parseAccess(text, /^Web token enabled:\s*(true|false)\s*$/m)),
      read('addresses', '本机地址', parseAddresses)
    ]).then(([health, mcp, web, ips]) => {
      renderHealth(health || {});
      renderAddresses(ips, health && health.listen);
      renderAccess('web-status', web);
      renderAccess('mcp-status', mcp && mcp.enabled);
      show('owners', mcp && mcp.owners);
      if (failed.length) {
        notify((message ? message + '。' : '') + failed.join('、') + '读取失败', 'warn');
      } else {
        notify(message || '状态已刷新', 'ok');
      }
    });
  }

  function clearResult() {
    $('secret').textContent = '';
    $('result-title').textContent = '';
    $('result').hidden = true;
  }

  function copyResult() {
    const source = $('secret');
    const button = $('copy');
    if (button.disabled || !source.textContent) return;
    button.disabled = true;
    Promise.resolve().then(() => navigator.clipboard.writeText(source.textContent)).catch(() => {
      // 直接选中结果区，避免在其他输入框中创建明文副本。
      if (!source.textContent) throw new Error('结果已清空');
      const selection = window.getSelection();
      const range = document.createRange();
      range.selectNodeContents(source);
      selection.removeAllRanges();
      selection.addRange(range);
      try {
        if (!document.execCommand('copy')) throw new Error('复制失败');
      } finally {
        selection.removeAllRanges();
      }
    }).then(
      () => notify('已复制临时结果', 'ok'),
      () => notify('复制失败，请长按结果手动复制', 'error')
    ).then(() => { button.disabled = false; });
  }

  const messages = new Map([
    ['change-address', '已切换监听地址，网页服务将在数秒内重启'],
    ['idle-on', '已写入无人值守设置'],
    ['idle-off', '已关闭无人值守模式'],
    ['black-on', '已开启启动黑屏，下次模块启动并本机解锁后生效'],
    ['black-off', '已关闭启动黑屏并恢复面板'],
    ['strict', '锁屏策略已切换为 strict'],
    ['swipe', '锁屏策略已切换为 swipe'],
    ['unpair', '已撤销网页配对'],
    ['web-off', '已关闭固定密码'],
    ['mcp-revoke', '已撤销 MCP 令牌'],
    ['restart', '已提交网页服务重启请求'],
    ['restore', '已恢复实体屏与触控'],
    ['doctor', '诊断完成'],
    ['logs', '已读取日志'],
    ['rotate', '日志已轮转']
  ]);
  const noRefresh = new Set(['pair', 'unpair', 'restart', 'restore', 'doctor', 'logs']);

  function run(id) {
    if (id === 'refresh') return refresh();
    const title = credentials.get(id);
    if (title || id === 'unpair' || id === 'web-off' || id === 'mcp-revoke') clearResult();
    return execute(id).then(text => {
      let message = messages.get(id);
      if (title) {
        if (!text) throw new Error('未收到凭据，请重新生成');
        show('result-title', title + ' · 临时结果');
        $('secret').textContent = text;
        $('result').hidden = false;
        $('result').scrollIntoView({ block: 'nearest' });
        message = '已生成' + title;
      } else if (id === 'logs' || id === 'doctor') {
        const output = $('output');
        output.textContent = text || '无输出';
        output.hidden = false;
        output.scrollTop = 0;
        output.scrollIntoView({ block: 'nearest' });
      }
      if (noRefresh.has(id)) notify(message, 'ok');
      else return refresh(message);
    });
  }

  const controls = document.querySelectorAll('main select, main button:not(#restore):not(#copy):not(#clear)');
  let busy = false;
  let restoring = false;

  function syncControls() {
    const available = hasBridge();
    $('guide').hidden = Boolean(available);
    $('refresh').disabled = busy;
    for (const control of controls) control.disabled = busy || !available;
    $('address').disabled = busy || !available || !addresses.size;
    $('change-address').disabled = busy || !available || !addresses.has($('address').value);
    // 即使诊断或刷新仍在等待，也可以立即请求恢复面板。
    $('restore').disabled = restoring || !available;
  }

  function handleClick(event) {
    const button = event.currentTarget;
    if (button.disabled) return;
    if (!hasBridge()) {
      syncControls();
      notify('请在 KernelSU Next 管理器中打开 WebUI', 'warn');
      return;
    }
    const id = button.id;
    const label = button.getAttribute('aria-label') || button.textContent.trim();
    if (id === 'restore') restoring = true;
    else busy = true;
    syncControls();
    notify('正在' + label + '…');
    run(id).catch(error => {
      notify(label + '失败 · ' + error.message, 'error');
    }).then(() => {
      if (id === 'restore') restoring = false;
      else busy = false;
      syncControls();
    });
  }

  for (const id of ['refresh', ...messages.keys(), ...credentials.keys()]) {
    $(id).addEventListener('click', handleClick);
  }
  $('address').addEventListener('change', syncControls);
  $('copy').addEventListener('click', copyResult);
  $('clear').addEventListener('click', clearResult);
  window.addEventListener('pagehide', clearResult);
  syncControls();
  if (hasBridge()) $('refresh').click();
})();
