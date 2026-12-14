// Telegram TGS is gzip-compressed, vector-only Bodymovin JSON.
// Limit the input timeline separately from the rendered sprite (at most
// 32 frames). Telegram also ships animations longer than three seconds.
const maxStickerSeconds = 10;
const maxStickerFrames = 600;

async function readTGS(blob) {
  if (!blob.size || blob.size > 65536) throw Error('TGS size');
  const reader = blob.stream().pipeThrough(new DecompressionStream('gzip')).getReader();
  const decoder = new TextDecoder('utf-8', { fatal: true });
  let size = 0, json = '';
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.length;
      if (size > 2 * 1024 * 1024) throw Error('TGS expansion');
      json += decoder.decode(value, { stream: true });
    }
  } finally { await reader.cancel(); }
  const data = JSON.parse(json + decoder.decode());
  if (![data.w, data.h].every(n => Number.isInteger(n) && n > 0 && n <= 512) ||
      ![data.ip, data.op, data.fr].every(Number.isFinite) || data.fr < 1 || data.fr > 60 ||
      data.ip < 0 || data.op <= data.ip || data.op > 10000 || data.op - data.ip > Math.min(maxStickerFrames, maxStickerSeconds * data.fr) ||
      !Array.isArray(data.layers) || data.fonts || data.chars || data.segments) throw Error('TGS metadata');
  const assets = data.assets || [];
  if (!Array.isArray(assets) || assets.length > 128 ||
      assets.some(a => !Array.isArray(a.layers) || a.p || a.u)) throw Error('TGS assets');
  let layers = 0;
  for (const list of [data.layers, ...assets.map(a => a.layers)]) {
    layers += list.length;
    if (layers > 512 || list.some(l => ![0, 3, 4].includes(l.ty))) throw Error('TGS layers');
  }
  return data;
}

self.onmessage = async function(event) {
  try {
    const data = await readTGS(event.data);
    const ready = new Promise((resolve, reject) => {
      self.Module = {
        locateFile: () => '/static/vendor/rlottie/rlottie-wasm.wasm',
        onRuntimeInitialized: resolve, onAbort: reject
      };
    });
    importScripts('/static/vendor/rlottie/rlottie-wasm.js');
    await ready;
    const player = new Module.RlottieWasm();
    player.load(JSON.stringify(data));
    const total = player.frames();
    if (!Number.isInteger(total) || total < 1 || total > maxStickerFrames + 1) throw Error('TGS frames');
    const duration = (data.op - data.ip) / data.fr;
    const frames = Math.min(total, Math.ceil(duration * 12), 32);
    const width = Math.max(1, Math.round(128 * data.w / Math.max(data.w, data.h)));
    const height = Math.max(1, Math.round(128 * data.h / Math.max(data.w, data.h)));
    const strip = new OffscreenCanvas(width * frames, height);
    const ctx = strip.getContext('2d');
    for (let i = 0; i < frames; i++) {
      const pixels = player.render(Math.floor(i * total / frames), width, height);
      ctx.putImageData(new ImageData(Uint8ClampedArray.from(pixels), width, height), width * i, 0);
    }
    player.delete();
    self.postMessage({ blob: await strip.convertToBlob(), width, height, frames, duration });
  } catch (_) { self.postMessage(null); }
};
