#!/usr/bin/env node
'use strict';
// macOS 外部设备令牌供给器（X-Device-Token）：从运行中的官方 WorkBuddy 主进程
// 已加载的 main/turing-sdk.js 调用 fetchDeviceToken，生成 v3:... 令牌。
//
// 本仓库不内置、不下载、不分发官方 SDK；令牌由本机官方 WorkBuddy 主进程生成。
// 仅支持 macOS，且需要官方 WorkBuddy.app 正在运行。脚本会在 127.0.0.1:9229
// 没有 Inspector 时向官方主进程发送 SIGUSR1 打开 Node Inspector（仅监听回环）。
//
// 用法：
//   node generate-macos-inspector.cjs --out <令牌文件>
//   node generate-macos-inspector.cjs --push http://127.0.0.1:7863 --api-key <面板api_key> [--uid <uid>] [--ttl 600]
//   node generate-macos-inspector.cjs --out <文件> --push <url> --api-key <key>   # 两者都做
// 可选：--app /Applications/WorkBuddy.app --timeout-ms 15000
//
// 安全：令牌只写入文件或 HTTPS 请求头，永不打印到 stdout/stderr。
const fs = require('node:fs');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

const APP_DEFAULT = '/Applications/WorkBuddy.app';
const INSPECTOR_PORT = 9229;
const MAX_LEN = 65536;

function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (!a.startsWith('--')) continue;
    const eq = a.indexOf('=');
    if (eq > 0) {
      out[a.slice(2, eq)] = a.slice(eq + 1);
    } else {
      const next = argv[i + 1];
      out[a.slice(2)] = next && !next.startsWith('--') ? (i++, next) : 'true';
    }
  }
  return out;
}

function validToken(tok) {
  if (typeof tok !== 'string') return false;
  const t = tok.trim();
  if (!t || t.length > MAX_LEN) return false;
  for (let i = 0; i < t.length; i++) {
    const c = t.charCodeAt(i);
    if (c < 0x21 || c > 0x7e) return false;
  }
  return true;
}

function findMainPid(appPath) {
  const binary = path.join(path.resolve(appPath), 'Contents', 'MacOS', 'Electron');
  let out = '';
  try {
    out = execFileSync('/bin/ps', ['-axo', 'pid=,args='], { encoding: 'utf8' });
  } catch (e) {
    throw new Error('无法执行 ps 查找官方 WorkBuddy 主进程: ' + (e && e.message ? e.message : e));
  }
  for (const line of out.split('\n')) {
    const m = line.trim().match(/^(\d+)\s+(.*)$/);
    if (m && m[2].trim() === binary) return Number(m[1]);
  }
  return null;
}

async function getInspectorUrl(appPath, timeoutMs) {
  const endpoint = `http://127.0.0.1:${INSPECTOR_PORT}/json/list`;
  let signaled = false;
  const deadline = Date.now() + Math.min(Math.max(timeoutMs, 3000), 20000);
  while (Date.now() < deadline) {
    try {
      const res = await fetch(endpoint, { signal: AbortSignal.timeout(800) });
      if (res.ok) {
        const list = await res.json();
        const target = list.find((t) => t && t.webSocketDebuggerUrl);
        if (target) return target.webSocketDebuggerUrl;
      }
    } catch {}
    if (!signaled) {
      const pid = findMainPid(appPath);
      if (!pid) {
        throw new Error('未找到运行中的官方 WorkBuddy 主进程，请先启动 WorkBuddy.app（或 --app 指定路径）');
      }
      try {
        process.kill(pid, 'SIGUSR1');
      } catch (e) {
        throw new Error('向 WorkBuddy 主进程发送 SIGUSR1 失败: ' + (e && e.message ? e.message : e));
      }
      signaled = true;
    }
    await new Promise((r) => setTimeout(r, 300));
  }
  throw new Error(`WorkBuddy Inspector 未在 127.0.0.1:${INSPECTOR_PORT} 就绪；确认官方 WorkBuddy 正在运行且 9229 未被其他程序占用`);
}

async function fetchToken({ timeoutMs }) {
  if (process.platform !== 'darwin') {
    throw new Error('此脚本仅支持 macOS 官方 WorkBuddy 客户端');
  }
  if (typeof WebSocket !== 'function') {
    throw new Error('需要 Node.js 22+（内置 WebSocket）');
  }
  const args = parseArgs(process.argv.slice(2));
  const appPath = args.app || process.env.WB_WORKBUDDY_APP || APP_DEFAULT;
  const wsUrl = await getInspectorUrl(appPath, timeoutMs);
  const ws = new WebSocket(wsUrl);
  try {
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('连接 WorkBuddy Inspector 超时')), Math.min(timeoutMs, 10000));
      ws.addEventListener('open', () => { clearTimeout(timer); resolve(); }, { once: true });
      ws.addEventListener('error', () => { clearTimeout(timer); reject(new Error('连接 WorkBuddy Inspector 失败')); }, { once: true });
    });
    const expr = `(async()=>{const k=Object.keys(require.cache).find(k=>k.endsWith('/main/turing-sdk.js'));if(!k)throw new Error('turing-sdk module not loaded in official WorkBuddy main process');const m=require.cache[k].exports;if(!m||typeof m.i!=='function')throw new Error('turing-sdk service export missing');const s=m.i();if(!s)throw new Error('turing-sdk service unavailable in official WorkBuddy');return await s.fetchDeviceToken({usingCachedMessage:true,includesOutdatedMessage:false,includesDeviceInfo:true,timeoutMs:${Math.max(1000, Math.trunc(timeoutMs))}});})()`;
    const result = await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('WorkBuddy Inspector 取令牌超时')), timeoutMs + 5000);
      ws.addEventListener('message', (ev) => {
        let m;
        try { m = JSON.parse(ev.data); } catch { return; }
        if (!m || m.id !== 1) return;
        clearTimeout(timer);
        if (m.error) return reject(new Error('Inspector: ' + (m.error.message || 'evaluate failed')));
        if (m.result && m.result.exceptionDetails) {
          const d = m.result.exceptionDetails;
          return reject(new Error('WorkBuddy 主进程取令牌失败: ' + (d.text || (d.exception && d.exception.description) || 'exception')));
        }
        resolve(m.result && m.result.result ? m.result.result.value : undefined);
      });
      ws.send(JSON.stringify({
        id: 1,
        method: 'Runtime.evaluate',
        params: { expression: expr, includeCommandLineAPI: true, awaitPromise: true, returnByValue: true },
      }));
    });
    const t = typeof result === 'string' ? result.trim() : '';
    if (!validToken(t)) throw new Error('官方 WorkBuddy 返回空令牌或非法字符');
    return t;
  } finally {
    try { ws.close(); } catch {}
  }
}

function writeAtomic(file, token) {
  fs.mkdirSync(path.dirname(path.resolve(file)), { recursive: true });
  const tmp = `${file}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, token + '\n', { mode: 0o600 });
  fs.renameSync(tmp, file);
}

async function pushToken({ base, apiKey, uid, token, ttl, timeoutMs }) {
  const url = base.replace(/\/+$/, '') + (uid ? `/panel/api/accounts/${encodeURIComponent(uid)}/device_token` : '/panel/api/device_token');
  const body = { token };
  if (ttl > 0) body.ttl_seconds = ttl;
  const res = await fetch(url, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + apiKey },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(timeoutMs),
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`面板 API ${res.status}: ${text.slice(0, 200)}`);
  return text;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  if (args.help || (!args.out && !args.push)) {
    process.stdout.write(fs.readFileSync(__filename, 'utf8').split('\n').slice(1, 16).join('\n') + '\n');
    return;
  }
  if (args.push && !args['api-key']) throw new Error('--push 需要 --api-key');
  const timeoutMs = Math.min(Math.max(Number(args['timeout-ms'] || 15000), 1000), 120000);
  const token = await fetchToken({ timeoutMs });
  let wrote = '';
  if (args.out) {
    writeAtomic(args.out, token);
    wrote = '文件 ' + args.out;
  }
  if (args.push) {
    await pushToken({
      base: args.push,
      apiKey: args['api-key'],
      uid: args.uid || '',
      token,
      ttl: Number(args.ttl || 0),
      timeoutMs,
    });
    wrote += (wrote ? ' + ' : '') + (args.uid ? '推送账号 ' + args.uid : '推送全局');
  }
  process.stdout.write(`device token ok (macOS inspector): len=${token.length} -> ${wrote}\n`);
}

main().catch((err) => {
  process.stderr.write('device token failed: ' + (err && err.message ? err.message : String(err)) + '\n');
  process.exit(1);
});
