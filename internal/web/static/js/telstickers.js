// Some cached documents carry only a generic MIME type. Recognize only the
// sticker formats our bounded decoders support, without fetching another copy.
async function telStickerBlob(blob) {
  const header = String.fromCharCode(...new Uint8Array(await blob.slice(0, 12).arrayBuffer()));
  let type;
  if (header.startsWith('\x1f\x8b\x08')) type = 'application/x-tgsticker';
  else if (header.startsWith('RIFF') && header.slice(8) === 'WEBP') type = 'image/webp';
  else if (header.startsWith('\x89PNG\r\n\x1a\n')) type = 'image/png';
  else if (header.startsWith('\x1a\x45\xdf\xa3')) type = 'video/webm';
  return type && type !== blob.type ? blob.slice(0, blob.size, type) : blob;
}

function telStickerReadyHTML(entry, m) {
  if (!entry.blob || !Number.isSafeInteger(m.id) ||
      !['image/webp', 'image/png', 'video/webm', 'application/x-tgsticker'].includes(entry.blob.type)) return '';
  const label = telSafeText(m.mediaName || telT('tel_media_sticker'));
  const role = 'group';
  return '<div class="tel-inline-player"><tel-sticker data-id="' + m.id + '" onclick="event.stopPropagation()" role="' + role + '" aria-label="' +
    telAttrQ(label) + '"><span>' + telEsc(label) + '</span></tel-sticker></div>';
}

// Read dimensions before handing a compressed image to a native decoder.
async function telStickerMediaValid(blob) {
  const webm = blob.type === 'video/webm';
  if (!blob.size || blob.size > (webm ? 256 : 512) * 1024) return false;
  const bytes = new Uint8Array(await blob.slice(0, 40).arrayBuffer());
  const text = String.fromCharCode(...bytes);
  if (webm) return text.startsWith('\x1a\x45\xdf\xa3');
  if (bytes.length < 30) return false;
  const view = new DataView(bytes.buffer);
  let width, height;
  if (blob.type === 'image/png' && text.startsWith('\x89PNG\r\n\x1a\n') && text.slice(12, 16) === 'IHDR') {
    width = view.getUint32(16);
    height = view.getUint32(20);
  } else if (blob.type === 'image/webp' && text.startsWith('RIFF') && text.slice(8, 12) === 'WEBP') {
    switch (text.slice(12, 16)) {
      case 'VP8 ':
        width = view.getUint16(26, true) & 0x3fff;
        height = view.getUint16(28, true) & 0x3fff;
        break;
      case 'VP8L': {
        const bits = view.getUint32(21, true);
        width = 1 + (bits & 0x3fff);
        height = 1 + ((bits >>> 14) & 0x3fff);
        break;
      }
      case 'VP8X':
        width = 1 + (view.getUint32(24, true) & 0xffffff);
        height = 1 + bytes[27] + (bytes[28] << 8) + (bytes[29] << 16);
        break;
    }
  }
  return width > 0 && width <= 512 && height > 0 && height <= 512;
}

if (typeof customElements !== 'undefined') {
  // A downloaded sticker keeps only its compressed sprite between views.
  const sprites = new WeakMap();
  let queue = Promise.resolve();
  function rasterize(blob, signal) {
    return new Promise(resolve => {
      const worker = new Worker('/static/js/telstickerworker.js');
      function finish(result) {
        clearTimeout(timeout);
        signal.removeEventListener('abort', abort);
        worker.terminate();
        resolve(result);
      }
      const abort = () => finish(null);
      const timeout = setTimeout(abort, 5000);
      signal.addEventListener('abort', abort, { once: true });
      worker.onmessage = event => finish(event.data);
      worker.onerror = abort;
      worker.postMessage(blob);
    });
  }

  customElements.define('tel-sticker', class extends HTMLElement {
    connectedCallback() {
      if (this.observer) {
        // Reparenting during a chat refresh can stop a native player.
        if (this.inView && !document.hidden && this.resumeVideo) this.resumeVideo();
        return;
      }
      this.style.cssText = 'display:grid;place-items:center;width:128px;height:128px;max-width:100%';
      this.onVisibility = () => {
        if (this.inView && !document.hidden) {
          if (this.resumeVideo) this.resumeVideo();
          else this.show();
        }
        else this.stop();
      };
      document.addEventListener('visibilitychange', this.onVisibility);
      this.observer = new IntersectionObserver(entries => {
        this.inView = entries[entries.length - 1].isIntersecting;
        this.onVisibility();
      });
      this.observer.observe(this);
    }

    disconnectedCallback() {
      // A synchronous conversation repaint moves the same preview into the
      // rebuilt card. Release the decoder only if it actually left the pane.
      queueMicrotask(() => {
        if (this.isConnected || !this.observer) return;
        this.inView = false;
        document.removeEventListener('visibilitychange', this.onVisibility);
        this.observer.disconnect();
        this.observer = null;
        this.stop();
        this.attachment = null;
      });
    }

    stop() {
      if (this.controller) this.controller.abort();
      this.controller = null;
      this.resumeVideo = null;
      if (this.animation) this.animation.cancel();
      this.animation = null;
      if (this.preview) this.preview.remove();
      this.preview = null;
      if (this.url) URL.revokeObjectURL(this.url);
      this.url = null;
      if (this.firstElementChild) this.firstElementChild.hidden = false;
    }

    showRetry(reason = 'tel_sticker_decode_error') {
      this.stop();
      const retry = document.createElement('button');
      retry.type = 'button';
      retry.className = 'tel-sticker-emoji';
      retry.textContent = this.firstElementChild.textContent;
      retry.setAttribute('aria-label', telT('tel_sticker_retry'));
      retry.title = telT(reason);
      retry.onclick = () => { this.stop(); this.show(); };
      this.firstElementChild.hidden = true;
      this.preview = retry;
      this.append(retry);
    }

    async show() {
      const entry = telAttachments.get(Number(this.dataset.id));
      if (this.controller || this.preview || !entry || !telAttachmentActive(entry)) return;
      this.attachment = entry;
      this.controller = new AbortController();
      const signal = this.controller.signal;
      const blob = entry.blob;
      try {
        let preview, sprite;
        if (blob.type === 'application/x-tgsticker') {
          if (!sprites.has(blob)) {
            const job = queue.then(async () => {
              if (signal.aborted || sprites.has(blob)) return;
              const result = await rasterize(blob, signal);
              if (result && !signal.aborted) sprites.set(blob, result);
            });
            queue = job.catch(() => {});
            await job;
          }
          sprite = sprites.get(blob);
          if (signal.aborted) return;
          if (!sprite) throw Error('sticker preview unavailable');
          preview = document.createElement('span');
          const strip = document.createElement('img');
          this.url = URL.createObjectURL(sprite.blob);
          strip.src = this.url;
          strip.alt = '';
          strip.style.cssText = 'display:block;max-width:none;width:' + sprite.width * sprite.frames + 'px;height:' + sprite.height + 'px';
          preview.style.cssText = 'direction:ltr;display:block;overflow:hidden;width:' + sprite.width + 'px;height:' + sprite.height + 'px';
          preview.append(strip);
          if (!matchMedia('(prefers-reduced-motion: reduce)').matches)
            this.animation = strip.animate([{ transform: 'translateX(0)' }, { transform: 'translateX(-100%)' }],
              { duration: sprite.duration * 1000, iterations: Infinity, easing: 'steps(' + sprite.frames + ', end)' });
        } else {
          if (!await telStickerMediaValid(blob)) {
            if (!signal.aborted) this.showRetry('tel_sticker_format_error');
            return;
          }
          if (signal.aborted) return;
          const webm = blob.type === 'video/webm';
          preview = document.createElement(webm ? 'video' : 'img');
          if (webm) {
            preview.loop = preview.playsInline = preview.muted = preview.defaultMuted = true;
            preview.preload = 'auto';
            preview.setAttribute('muted', '');
            preview.setAttribute('playsinline', '');
            const checkLimits = () => {
              if (!signal.aborted && (preview.videoWidth > 512 || preview.videoHeight > 512 ||
                  (Number.isFinite(preview.duration) && preview.duration > 10) ||
                  preview.currentTime > 10)) this.showRetry('tel_sticker_format_error');
            };
            preview.onloadedmetadata = preview.ondurationchange = preview.ontimeupdate = checkLimits;
            preview.tabIndex = 0;
            let playRequested = !matchMedia('(prefers-reduced-motion: reduce)').matches;
            this.resumeVideo = () => {
              if (playRequested && preview.paused && !signal.aborted) preview.play().catch(() => {});
            };
            const toggle = () => {
              playRequested = preview.paused;
              if (playRequested) {
                preview.play().catch(err => {
                  if (!signal.aborted && err.name === 'NotSupportedError') this.showRetry('tel_sticker_video_error');
                });
              } else preview.pause();
            };
            preview.setAttribute('role', 'button');
            preview.setAttribute('aria-label', telT('media_play'));
            preview.onclick = toggle;
            preview.onkeydown = event => {
              if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); toggle(); }
            };
            preview.autoplay = playRequested;
          } else preview.alt = '';
          preview.style.cssText = 'display:block;max-width:128px;max-height:128px;object-fit:contain';
          this.url = URL.createObjectURL(blob);
          preview.onerror = () => { if (!signal.aborted) this.showRetry(webm ? 'tel_sticker_video_error' : 'tel_sticker_decode_error'); };
          preview.src = this.url;
          if (!webm) {
            const open = document.createElement('button');
            open.type = 'button';
            open.className = 'tel-photo-open';
            open.setAttribute('aria-label', telT('media_open'));
            open.onclick = () => {
              if (telAttachmentActive(entry) && !signal.aborted)
                showImageLightbox(entry.url || this.url, entry.name || this.getAttribute('aria-label'));
            };
            open.append(preview);
            preview = open;
          }
        }
        this.firstElementChild.hidden = true;
        this.preview = preview;
        this.append(preview);
        if (this.resumeVideo) this.resumeVideo();
      } catch (_) { if (!signal.aborted) this.showRetry(); }
    }
  });
}
