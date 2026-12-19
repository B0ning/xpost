"""Build the offline card glyph pack from the bundled Noto Color Emoji font.

Run from the repository root with Python 3.11+ in a virtual environment:
  python -m pip install fonttools==4.69.1 brotli==1.2.1 uharfbuzz==0.57.0 emoji==2.16.0 resvg-py==0.5.0
  python scripts/build-card-emoji.py

The source font is Copyright 2022 Google Inc., SIL OFL 1.1. The license from
https://raw.githubusercontent.com/google/fonts/main/ofl/notocoloremoji/OFL.txt
is also included in the generated pack.
"""
import io
import struct
import xml.etree.ElementTree as ET
from pathlib import Path

import emoji
import resvg_py
import uharfbuzz as hb
from fontTools.ttLib import TTFont

ROOT = Path(__file__).resolve().parents[1]
CARD = ROOT / 'go/internal/card'
SVG = 'http://www.w3.org/2000/svg'
XLINK = 'http://www.w3.org/1999/xlink'
ET.register_namespace('', SVG)
ET.register_namespace('xlink', XLINK)


def sequences(font):
    # Use the actual GSUB table for ligatures, including skin tones and flags.
    buf = io.BytesIO()
    font.flavor = None
    font.save(buf)
    face = hb.Font(hb.Face(buf.getvalue()))
    for key, info in sorted(emoji.EMOJI_DATA.items()):
        # Text-presentation characters such as copyright need VS16 for color.
        if len(key) == 1 and info['status'] == emoji.STATUS['unqualified']:
            continue
        run = hb.Buffer()
        run.add_str(key)
        run.guess_segment_properties()
        hb.shape(face, run)
        glyphs = run.glyph_infos
        if len(glyphs) == 1 and glyphs[0].codepoint:
            yield key, glyphs[0].codepoint


def pictures(font, wanted):
    # Several thousand glyphs can share a single SVG. Bring only the paths and
    # gradients referenced by this glyph into its standalone viewBox.
    for doc in font['SVG '].docList:
        root = ET.fromstring(doc.data)
        ids = {node.get('id'): node for node in root.iter() if node.get('id')}
        for gid in range(doc.startGlyphID, doc.endGlyphID + 1):
            if gid not in wanted or f'glyph{gid}' not in ids:
                continue
            group = ids[f'glyph{gid}']
            picture = ET.Element('{%s}svg' % SVG, viewBox='0 -987 1275 1275', width='48', height='48')
            defs = ET.SubElement(picture, 'defs')
            seen = set()
            pending = [group]
            while pending:
                node = pending.pop()
                for child in node.iter():
                    for name, value in child.attrib.items():
                        ref = value[1:] if name == f'{{{XLINK}}}href' else value[5:-1] if value.startswith('url(#') else ''
                        if ref and ref not in seen:
                            seen.add(ref)
                            pending.append(ids[ref])
                            defs.append(ids[ref])
            picture.append(group)
            xml = ET.tostring(picture, encoding='unicode')
            yield gid, resvg_py.svg_to_bytes(svg_string=xml, skip_system_fonts=True)


def main():
    font = TTFont(ROOT / 'assets/fonts/NotoColorEmoji.woff2')
    keys = dict(sequences(font))
    data = bytearray()
    index = {}
    for gid, png in pictures(font, set(keys.values())):
        index[gid] = (len(data), len(png))
        data.extend(png)
    if len(index) < 3000:
        raise ValueError(f'Incomplete font, only {len(index)} glyphs')
    header = (font['name'].getDebugName(0) + '\n').encode() + (CARD / 'emoji-OFL.txt').read_bytes().replace(b'\r\n', b'\n')
    with (CARD / 'emoji.bin').open('wb') as out:
        out.write(header + b'\0')
        for key, gid in keys.items():
            if gid not in index:
                continue
            raw = key.encode()
            if len(raw) > 255:
                raise ValueError(f'sequence too long for one-byte length: {key!r}')
            out.write(struct.pack('<B', len(raw)) + raw + struct.pack('<II', *index[gid]))
        out.write(b'\0')
        out.write(data)
        print(f'{len(index)} glyphs, {sum(gid in index for gid in keys.values())} sequences, {out.tell()} bytes')


if __name__ == '__main__':
    main()
