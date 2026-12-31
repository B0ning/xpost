import { h } from './dom.js';
import { diagnosticPanel, LocalFailure, reportFailure } from './diagnostics.js';
import { imageProxy, saveImageFiles } from './media-resources.js';
import { imageFilename, mediaImageUrl } from './post-data.js';
import { ExportSizeError, renderImage, renderPreview } from './post-export.js';

function openModal({ title, closeLabel, trigger, restore, className = '', onClose }) {
  const controller = new AbortController();
  const overflow = document.body.style.overflow;
  const dialog = h('dialog', { class: `viewer-overlay ${className}`, role: 'dialog', 'aria-label': title, 'aria-modal': 'true' });
  const close = () => {
    if (!dialog.open) return;
    window.removeEventListener('pagehide', close);
    controller.abort();
    dialog.close();
    dialog.remove();
    document.body.style.overflow = overflow;
    (trigger?.isConnected ? trigger : restore?.())?.focus({ preventScroll: true });
    onClose?.();
  };
  const closeButton = h('button', { class: 'viewer-close', type: 'button', autofocus: '', 'aria-label': closeLabel, onClick: close }, '×');
  dialog.addEventListener('cancel', (event) => { event.preventDefault(); close(); });
  dialog.addEventListener('click', (event) => { if (event.target === dialog) close(); });
  dialog.addEventListener('keydown', (event) => {
    if (event.key !== 'Tab') return;
    const controls = [...dialog.querySelectorAll('button, select, input')]
      .filter((node) => !node.disabled && node.getAttribute('aria-disabled') !== 'true' && node.getClientRects().length > 0);
    const end = event.shiftKey ? controls[0] : controls.at(-1);
    if (document.activeElement !== end) return;
    event.preventDefault();
    (event.shiftKey ? controls.at(-1) : controls[0]).focus();
  });
  const show = (...children) => {
    dialog.append(...children);
    document.body.append(dialog);
    document.body.style.overflow = 'hidden';
    dialog.showModal();
    window.addEventListener('pagehide', close, { once: true });
    closeButton.focus({ preventScroll: true });
  };
  return { dialog, close, show, closeButton, signal: controller.signal };
}

function zoomable(dialog, image) {
  const button = h('button', {
    class: 'viewer-zoom', type: 'button', 'aria-label': '放大或还原图片', 'aria-pressed': 'false',
    onClick: () => {
      const zoomed = dialog.classList.toggle('zoomed');
      button.setAttribute('aria-pressed', String(zoomed));
    },
  }, image);
  return button;
}

export async function openExportDialog(getSnapshot, trigger, onClose) {
  const { dialog, close, show, closeButton, signal } = openModal({
    title: '导出预览', className: 'export-overlay', closeLabel: '关闭预览', trigger, onClose,
  });
  const status = h('p', { class: 'viewer-status', role: 'status' }, '正在生成预览…');
  const image = h('img', { class: 'viewer-image', alt: '导出图片预览' });
  const zoom = zoomable(dialog, image);
  zoom.hidden = true;
  const diagnostics = diagnosticPanel();
  const format = h('select', { class: 'export-format', 'aria-label': '导出格式' },
    h('option', { value: 'image/png' }, 'PNG'), h('option', { value: 'image/jpeg' }, 'JPEG'));
  const paginate = h('input', { type: 'checkbox', class: 'export-paginate' });
  const noMedia = h('input', { type: 'checkbox', class: 'export-no-media' });
  const save = h('button', { class: 'btn btn-primary', type: 'button', disabled: '' }, '确认导出');
  const options = h('div', { class: 'viewer-actions' },
    h('label', { class: 'export-option' }, '格式', format),
    h('label', { class: 'export-option' }, paginate, ' 分页（长图切块）'),
    h('label', {
      class: 'export-option',
      title: '隐藏帖子配图、外链卡与文章封面，保留文字、头像和二维码',
    }, noMedia, ' 无图模式'),
    h('button', { class: 'btn btn-ghost', type: 'button', onClick: close }, '取消'), save, diagnostics);
  format.disabled = paginate.disabled = noMedia.disabled = true;
  show(h('div', { class: 'viewer-bar' }, h('span', { class: 'viewer-counter' }, '导出预览'), closeButton),
    h('div', { class: 'viewer-stage' }, status, zoom), options);

  let snapshot;
  let preview;
  let previewedNoMedia = null;
  let objectUrl;
  let previewAbort;
  let previewGeneration = 0;
  const clearPreview = () => {
    preview = null;
    previewedNoMedia = null;
    previewAbort?.abort();
    previewAbort = null;
    image.removeAttribute('src');
    if (objectUrl) {
      URL.revokeObjectURL(objectUrl);
      objectUrl = null;
    }
  };
  signal.addEventListener('abort', clearPreview, { once: true });
  const report = (op, error) => {
    if (signal.aborted) return;
    reportFailure(diagnostics, op, error, snapshot?.reference,
      error instanceof ExportSizeError ? error.message : '');
  };
  const loadPreview = async () => {
    if (!snapshot || signal.aborted) return;
    const generation = ++previewGeneration;
    previewAbort?.abort();
    const controller = new AbortController();
    previewAbort = controller;
    const previewSignal = AbortSignal.any([signal, controller.signal]);
    const requestedNoMedia = noMedia.checked;
    controller.signal.addEventListener('abort', () => image.removeAttribute('src'), { once: true });
    preview = null;
    previewedNoMedia = null;
    image.removeAttribute('src');
    if (objectUrl) {
      URL.revokeObjectURL(objectUrl);
      objectUrl = null;
    }
    zoom.hidden = true;
    status.textContent = '正在生成预览…';
    format.disabled = paginate.disabled = noMedia.disabled = save.disabled = true;
    try {
      const next = await renderPreview(snapshot.tweet, {
        signal: previewSignal,
        mediaFetch: snapshot.mediaFetch,
        noMedia: requestedNoMedia,
        onMediaError: (error) => {
          if (!previewSignal.aborted) report('export-preview', error);
        },
      });
      if (signal.aborted || controller.signal.aborted || generation !== previewGeneration) return;
      const url = URL.createObjectURL(next.blob);
      objectUrl = url;
      image.src = url;
      await image.decode();
      if (signal.aborted || controller.signal.aborted || generation !== previewGeneration) return;
      preview = next;
      previewedNoMedia = requestedNoMedia;
      status.textContent = next.firstPage ? '内容较长，预览仅显示第一页。请分页导出。' : '';
      zoom.hidden = false;
      paginate.checked = next.firstPage;
      format.disabled = paginate.disabled = noMedia.disabled = save.disabled = false;
    } catch (error) {
      if (signal.aborted || controller.signal.aborted || generation !== previewGeneration) return;
      preview = null;
      previewedNoMedia = null;
      image.removeAttribute('src');
      if (objectUrl) {
        URL.revokeObjectURL(objectUrl);
        objectUrl = null;
      }
      status.textContent = '未能生成预览。';
      report('export-preview', error);
      format.disabled = paginate.disabled = noMedia.disabled = false;
      save.disabled = true;
    }
  };
  noMedia.addEventListener('change', () => { loadPreview(); });
  save.addEventListener('click', async () => {
    if (save.disabled || save.getAttribute('aria-disabled') === 'true' || !preview ||
        previewedNoMedia !== noMedia.checked) return;
    save.setAttribute('aria-disabled', 'true');
    save.textContent = '生成中…';
    format.disabled = paginate.disabled = noMedia.disabled = true;
    let operation = 'export-render';
    try {
      const output = format.value === 'image/png' && !paginate.checked && !preview.firstPage
        ? preview.blob
        : await renderImage(snapshot.tweet, {
          signal,
          mediaFetch: snapshot.mediaFetch,
          noMedia: noMedia.checked,
          onMediaError: (error) => report('export-render', error),
          mime: format.value,
          paginate: paginate.checked,
        });
      signal.throwIfAborted();
      operation = 'export-save';
      const blobs = Array.isArray(output) ? output : [output];
      const base = imageFilename(snapshot.tweet).replace(/\.png$/, '');
      await saveImageFiles(blobs, (blob, index) => `${base}${blobs.length > 1 ? `-${index + 1}` : ''}${blob.type === 'image/jpeg' ? '.jpg' : '.png'}`,
        { signal, share: matchMedia('(pointer: coarse)').matches });
      close();
    } catch (error) {
      if (signal.aborted) return;
      report(operation, error);
      format.disabled = paginate.disabled = noMedia.disabled = false;
      save.disabled = false;
      save.removeAttribute('aria-disabled');
      save.textContent = '确认导出';
      save.focus({ preventScroll: true });
    }
  });
  try {
    snapshot = await getSnapshot();
    if (signal.aborted) return;
    await loadPreview();
  } catch (error) {
    if (signal.aborted) return;
    status.textContent = '未能生成预览。';
    report('export-preview', error);
  }
}

export function showViewer(photos, startIndex, { tweet, reference, mediaFetch }, trigger, restore) {
  const { dialog, close, show, closeButton, signal } = openModal({ title: '图片查看器', closeLabel: '关闭查看器', trigger, restore });
  let index = startIndex;
  let current;
  let objectUrl;
  let currentBlob;
  const counter = h('span', { class: 'viewer-counter', 'aria-live': 'polite' });
  const image = h('img', { class: 'viewer-image', alt: '' });
  const zoom = zoomable(dialog, image);
  const status = h('p', { class: 'viewer-status', role: 'status' });
  const diagnostics = diagnosticPanel();
  const save = h('button', { class: 'btn btn-primary', type: 'button' }, '保存 / 分享');
  const clearImage = () => {
    current?.abort();
    image.removeAttribute('src');
    if (objectUrl) URL.revokeObjectURL(objectUrl);
    objectUrl = '';
    currentBlob = null;
  };
  const report = (op, error) => reportFailure(diagnostics, op, error, reference);
  signal.addEventListener('abort', clearImage, { once: true });

  async function go(next) {
    clearImage();
    const session = new AbortController();
    current = session;
    index = (next + photos.length) % photos.length;
    counter.textContent = `${index + 1} / ${photos.length}`;
    const photo = photos[index];
    const src = imageProxy(mediaImageUrl(photo));
    image.alt = photo.alt || `帖子图片 ${index + 1}`;
    diagnostics.hidden = true;
    status.textContent = '正在加载图片…';
    try {
      const { blob, reference: resource } = await mediaFetch(src, { signal: session.signal });
      if (session.signal.aborted) return;
      objectUrl = URL.createObjectURL(blob);
      image.src = objectUrl;
      try { await image.decode(); } catch { throw new LocalFailure('browser', resource); }
      if (!session.signal.aborted) {
        currentBlob = blob;
        status.textContent = '';
      }
    } catch (error) {
      if (session.signal.aborted) return;
      clearImage();
      status.textContent = '';
      report('photo-load', error);
    }
  }

  save.addEventListener('click', async () => {
    if (save.getAttribute('aria-disabled') === 'true') return;
    save.setAttribute('aria-disabled', 'true');
    const selected = index;
    try {
      const src = imageProxy(mediaImageUrl(photos[selected]));
      const blob = currentBlob ?? (await mediaFetch(src, { signal })).blob;
      const filename = imageFilename(tweet).replace(/\.png$/, '') + `-${selected + 1}.jpg`;
      await saveImageFiles([blob], () => filename, { signal, share: true });
      close();
    } catch (error) {
      if (!signal.aborted) {
        report('photo-save', error);
        save.removeAttribute('aria-disabled');
        save.focus({ preventScroll: true });
      }
    }
  });

  const navigate = (step, label, mark, className) => h('button', {
    class: `viewer-nav ${className}`, type: 'button', 'aria-label': label, onClick: () => go(index + step),
  }, mark);
  const multiple = photos.length > 1;
  dialog.addEventListener('keydown', (event) => {
    if (!multiple || (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight')) return;
    event.preventDefault();
    go(index + (event.key === 'ArrowLeft' ? -1 : 1));
  });
  show(h('div', { class: 'viewer-bar' }, counter, closeButton),
    h('div', { class: 'viewer-stage' },
      multiple ? navigate(-1, '上一张', '‹', 'viewer-prev') : null, zoom,
      multiple ? navigate(1, '下一张', '›', 'viewer-next') : null, status),
    h('div', { class: 'viewer-actions' }, save, diagnostics));
  go(index);
}
