'use strict';

// refresh_device_token.cjs — 从本机官方 WorkBuddy 桌面端的 Turing SDK 获取真实
// X-Device-Token，原子写入 data/device_token 供网关 upstream.device_token_file 读取。
//
// 背景：上游 5.13.x 起要求请求带 X-Device-Token，缺失会被判异常会话并 401
// "Session has been revoked"。令牌由官方 Windows/macOS 原生模块 turing-sdk 向
// tdid.m.qq.com 实时签发，格式 `v3:...`，长度约 1.2-1.3KB；官方端软过期 5 分钟、
// 后台每 5 分钟刷新一次。网关配置 upstream.device_token_script 后由内置供给器每
// 5 分钟自动调用本脚本（与官方端软过期周期一致）；也可独立配合计划任务运行。
//
// 用法：
//   node scripts/refresh_device_token.cjs [输出文件路径]
// 默认输出：<仓库根>/data/device_token
//
// 不打印令牌明文；失败时不覆盖已有令牌文件。

const fs = require('node:fs');
const path = require('node:path');

const ROOT = path.resolve(__dirname, '..');
const OUT = path.resolve(process.argv[2] || path.join(ROOT, 'data', 'device_token'));
const TIMEOUT_MS = 15000;

function versionKey(dir) {
  const m = /^(\d+)\.(\d+)\.(\d+)$/.exec(path.basename(dir));
  return m ? [Number(m[1]), Number(m[2]), Number(m[3])] : null;
}

function compareVersions(a, b) {
  for (let i = 0; i < 3; i++) {
    if (a[i] !== b[i]) return a[i] - b[i];
  }
  return 0;
}

function findOfficialApp() {
  // 用户的 LOCALAPPDATA 可能在 C 盘，而官方客户端实际装在当前用户目录所在盘
  // （例如 D:\Users\yw\AppData\Local\Programs\WorkBuddy\versions）。各盘符都扫一遍。
  const homeName = process.env.USERPROFILE ? path.basename(process.env.USERPROFILE) : '';
  const drives = [...new Set([
    path.parse(process.env.LOCALAPPDATA || '').root,
    path.parse(process.env.USERPROFILE || '').root,
    'C:\\',
    'D:\\',
  ].filter((d) => d && d !== path.parse('').root))];
  const roots = [
    process.env.LOCALAPPDATA && path.join(process.env.LOCALAPPDATA, 'Programs', 'WorkBuddy', 'versions'),
    process.env.USERPROFILE && path.join(process.env.USERPROFILE, 'AppData', 'Local', 'Programs', 'WorkBuddy', 'versions'),
    ...drives.flatMap((d) => [
      path.join(d, 'Users', homeName, 'AppData', 'Local', 'Programs', 'WorkBuddy', 'versions'),
      path.join(d, 'Program Files', 'WorkBuddy', 'versions'),
    ]),
  ].filter(Boolean);

  const candidates = [];
  for (const root of roots) {
    if (!fs.existsSync(root)) continue;
    let entries;
    try {
      entries = fs.readdirSync(root, { withFileTypes: true });
    } catch {
      continue;
    }
    for (const ent of entries) {
      if (!ent.isDirectory()) continue;
      const v = versionKey(ent.name);
      if (!v) continue;
      const dir = path.join(root, ent.name);
      const sdk = path.join(dir, 'resources', 'app.asar.unpacked', 'native', 'turing-sdk', 'index.cjs');
      if (fs.existsSync(sdk)) candidates.push({ dir, version: ent.name, sdk });
    }
  }
  if (!candidates.length) return null;
  candidates.sort((a, b) => compareVersions(versionKey(b.dir), versionKey(a.dir)));
  return candidates[0];
}

function readProduct(app) {
  const p = path.join(app.dir, 'resources', 'app.asar.unpacked', 'cli', 'product.json');
  const product = JSON.parse(fs.readFileSync(p, 'utf8'));
  const channelId = product?.config?.turingSdk?.channelId;
  if (!Number.isInteger(channelId) || channelId <= 0 || channelId > 2147483647) {
    throw new Error('invalid turingSdk.channelId in product.json');
  }
  return {
    channelId,
    productName: product.applicationName || product.productName || 'WorkBuddy',
  };
}

async function main() {
  const app = findOfficialApp();
  if (!app) {
    throw new Error('official WorkBuddy turing-sdk not found in local installation');
  }
  const product = readProduct(app);
  const sdk = require(app.sdk);
  if (!sdk.isSupported()) {
    throw new Error(`turing sdk unsupported: ${sdk.getLoadError() || 'unknown'}`);
  }
  sdk.configure(product.channelId, product.productName, app.version);
  const token = await sdk.fetchDeviceToken({
    usingCachedMessage: true,
    includesOutdatedMessage: false,
    includesDeviceInfo: true,
    timeoutMs: TIMEOUT_MS,
  });
  if (typeof token !== 'string' || !/^v3:/i.test(token) || token.length < 1000 || token.length > 4096) {
    throw new Error(`unexpected device token shape (len=${typeof token === 'string' ? token.length : 'n/a'})`);
  }

  fs.mkdirSync(path.dirname(OUT), { recursive: true });
  let old = '';
  try {
    old = fs.readFileSync(OUT, 'utf8').trim();
  } catch {
    // 首次生成，允许缺失
  }
  if (old === token) {
    console.log(`[device-token] unchanged channel=${product.channelId} version=${app.version} len=${token.length} -> ${OUT}`);
    return;
  }
  const tmp = `${OUT}.tmp.${process.pid}`;
  fs.writeFileSync(tmp, token, { mode: 0o600 });
  fs.renameSync(tmp, OUT);
  console.log(`[device-token] refreshed channel=${product.channelId} version=${app.version} len=${token.length} -> ${OUT}`);
}

main().catch((err) => {
  console.error('[device-token] FAILED:', err && err.message ? err.message : String(err));
  process.exitCode = 1;
});
