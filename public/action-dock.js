// The mobile dock reserves its measured footprint, not a nominal button count.
export function mountActionDock(actions, input, fitInput) {
  const mobile = matchMedia('(max-width: 960px)');
  const viewport = window.visualViewport;
  const page = actions.closest('.page');
  const form = input.form;
  let frame = 0;
  let editorPriority = false;

  function layout() {
    frame = 0;
    if (!mobile.matches) {
      for (const property of ['--dock-inset', '--dock-height', '--dock-reserve']) page.style.removeProperty(property);
      fitInput();
      editorPriority = false;
      return;
    }
    const height = viewport?.height ?? innerHeight;
    const inset = Math.max(0, innerHeight - height - (viewport?.offsetTop ?? 0));
    page.style.setProperty('--dock-height', `${height}px`);
    page.style.setProperty('--dock-inset', `${inset}px`);
    fitInput();
    page.style.setProperty('--dock-reserve', `${Math.ceil(actions.getBoundingClientRect().height + inset)}px`);
    if (editorPriority || form.contains(document.activeElement)) {
      // Scroll only the dock. Calling scrollIntoView would move the post or
      // pan the visual viewport a second time during keyboard resize.
      const outer = actions.getBoundingClientRect();
      const editor = input.getBoundingClientRect();
      const submit = form.querySelector('button').getBoundingClientRect();
      const bottom = Math.max(editor.bottom, submit.bottom);
      if (editor.top < outer.top + 4) actions.scrollTop += editor.top - outer.top - 4;
      else if (bottom > outer.bottom - 4) actions.scrollTop += bottom - outer.bottom + 4;
    }
    editorPriority = false;
  }
  const queueLayout = () => { if (!frame) frame = requestAnimationFrame(layout); };
  const resize = () => {
    const height = viewport?.height ?? innerHeight;
    editorPriority = height < 500 && !actions.contains(document.activeElement);
    queueLayout();
  };
  new ResizeObserver(queueLayout).observe(actions);
  window.addEventListener('resize', resize);
  mobile.addEventListener('change', resize);
  viewport?.addEventListener('resize', resize);
  viewport?.addEventListener('scroll', queueLayout);
  form.addEventListener('focusin', queueLayout);
  input.addEventListener('input', queueLayout);
  editorPriority = (viewport?.height ?? innerHeight) < 500;
  layout();
}
