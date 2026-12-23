// Inspect rendered glyphs, not just computed CSS or unchanged DOM strings.
async function assertPlainTextFonts(page, selectors, { textarea = false } = {}) {
  await page.evaluate(async () => { await document.fonts.ready; });
  const cdp = await page.context().newCDPSession(page);
  const fontsBySelector = {};
  try {
    await cdp.send('DOM.enable');
    await cdp.send('CSS.enable');
    const { root } = await cdp.send('DOM.getDocument', textarea ? { depth: -1, pierce: true } : {});
    for (const selector of selectors) {
      const { nodeId } = await cdp.send('DOM.querySelector', { nodeId: root.nodeId, selector });
      if (!nodeId) throw new Error(`Missing font probe text: ${selector}`);
      let targets = [nodeId];
      if (textarea) {
        // Chromium renders the textarea value inside its user-agent shadow tree.
        const { node } = await cdp.send('DOM.describeNode', { nodeId, depth: 2, pierce: true });
        targets = node.shadowRoots?.[0]?.children?.map((child) => child.nodeId).filter(Boolean) ?? [];
      }
      const used = [];
      for (const target of targets) {
        const { fonts } = await cdp.send('CSS.getPlatformFontsForNode', { nodeId: target });
        used.push(...fonts.filter((font) => font.glyphCount > 0));
      }
      if (!used.length || used.some((font) => /emoji/i.test(`${font.familyName} ${font.postScriptName}`))) {
        throw new Error(`Plain text selected the wrong font for ${selector}: ${JSON.stringify(used)}`);
      }
      fontsBySelector[selector] = used.map((font) => font.familyName);
    }
    return fontsBySelector;
  } finally {
    await cdp.detach();
  }
}

export function assertPasteInputFonts(page) {
  return assertPlainTextFonts(page, ['#go-input'], { textarea: true });
}

export function assertPostTextFonts(page) {
  return assertPlainTextFonts(page, ['.qr-url', '.card-main .handle', '.card-main .text .post-line',
    '.card-main .stat', '.card-main .stat-date']);
}
