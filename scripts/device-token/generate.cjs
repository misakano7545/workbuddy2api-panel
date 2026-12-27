#!/usr/bin/env node
'use strict';
// 外部设备令牌供给器（X-Device-Token）：调用官方 WorkBuddy 桌面端自带的
// native/turing-sdk 生成 v3:... 令牌，原子写文件或推送给面板 API。
//
// 本仓库不内置、不下载官方 SDK / Node / Wine；请从自己已安装的官方桌面端目录
// 拷贝 native/turing-sdk（以及 Windows 版 node.exe）。外部每 3–4 分钟跑一次。
//
// 用法：
//   node generate.cjs --sdk <turing-sdk目录> --out <令牌文件>
//   node generate.cjs --sdk <...> --push http://127.0.0.1:7863 --api-key <面板api_key> [--uid <uid>] [--ttl 600]
//   node generate.cjs --sdk <...> --out <文件> --push <url> --api-key <key>   # 两者都做
// 可选：--channel 109144 --product WorkBuddy --version 5.13.2
//
// 安全：令牌只写入文件或 HTTPS 请求头，永不打印到 stdout/stderr。
const fs = require('node:fs');
const path = require('node:path');

const MAX_LEN = 65536; // 与网关默认 device_token_max_len 对齐（#441：真机 5.13.x 令牌实测 22–30KB，旧 4096 会误拒）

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

async function fetchToken({ sdkDir, channel, product, version, timeoutMs }) {
  // 与内置供给器同口径：优先官方 index.cjs；国内客户端可能只有原生模块（社区实测缺
  // index.cjs），此时直载 build/Release/turing_sdk.node。
  const shim = path.join(sdkDir, 'index.cjs');
  const native = path.join(sdkDir, 'build', 'Release', 'turing_sdk.node');
  let entry = null;
  if (fs.existsSync(shim)) entry = shim;
  else if (fs.existsSync(native)) entry = native;
  if (!entry) throw new Error('SDK 目录缺少 index.cjs 与 build/Release/turing_sdk.node: ' + sdkDir);
  const binding = require(entry);
  if (typeof binding.isSupported === 'function' && !binding.isSupported()) {
    const why = typeof binding.getLoadError === 'function' ? binding.getLoadError() : 'unsupported';
    throw new Error('SDK 不支持当前平台: ' + why);
  }
  if (typeof binding.configure !== 'function' || typeof binding.fetchDeviceToken !== 'function') {
    throw new Error('SDK 缺少 configure / fetchDeviceToken');
  }
  binding.configure(Number(channel), product, version);
  const token = await binding.fetchDeviceToken({
    usingCachedMessage: true,
    includesOutdatedMessage: false,
    includesDeviceInfo: true,
    timeoutMs,
  });
  const t = typeof token === 'string' ? token.trim() : '';
  if (!validToken(t)) throw new Error('SDK 返回空令牌或非法字符');
  return t;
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
  if (args.help || (!args.sdk && !args.out && !args.push)) {
    process.stdout.write(fs.readFileSync(__filename, 'utf8').split('\n').slice(1, 16).join('\n') + '\n');
    return;
  }
  const sdkDir = args.sdk || process.env.WB_TURING_SDK_DIR;
  if (!sdkDir) throw new Error('缺少 --sdk（官方桌面端 native/turing-sdk 目录）');
  if (!args.out && !args.push) throw new Error('需要 --out 或 --push 至少一个');
  if (args.push && !args['api-key']) throw new Error('--push 需要 --api-key');

  const timeoutMs = Number(args['timeout-ms'] || 15000);
  const token = await fetchToken({
    sdkDir,
    channel: args.channel || process.env.WB_TURING_CHANNEL || '109144',
    product: args.product || process.env.WB_TURING_PRODUCT || 'WorkBuddy',
    version: args.version || process.env.WB_TURING_VERSION || '5.13.2',
    timeoutMs,
  });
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
  // 只输出长度，不输出令牌正文。
  process.stdout.write(`device token ok: len=${token.length} -> ${wrote}\n`);
}

main().catch((err) => {
  process.stderr.write('device token failed: ' + (err && err.message ? err.message : String(err)) + '\n');
  process.exit(1);
});
