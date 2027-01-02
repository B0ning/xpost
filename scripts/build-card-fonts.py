"""Build the Unicode fallback font pack that the card renderer embeds.

Run from the repository root with Python 3.11+ in a virtual environment:
  python -m pip install fonttools==4.69.1 uharfbuzz==0.57.0
  python scripts/build-card-fonts.py

The pack covers what PingFang SC and Noto Sans SC do not. Sources are the Noto
families at the pinned Google Fonts commit below, each SIL OFL 1.1; every family's
OFL.txt is included in the pack. Downloads are cached in .local/noto.

Output (go/internal/card/fonts.bin) is a ZIP archive with a fixed timestamp:
  index.txt      one line per font: "<name> <owned> <covered>", both as comma-
                 separated hexadecimal code points or a-b spans. A code point is
                 owned by exactly one font, the one used when it stands alone;
                 covered adds what the font can also shape within its own script
  <name>.ttf     subset without hinting; layout tables are kept for shaping
  OFL/<name>.txt license

It also trims assets/fonts/NotoSansSC-Medium.ttf, in place, to what PingFang SC
cannot draw (see trim_secondary), and writes go/internal/card/testdata/shaping.json: reference HarfBuzz results
for SAMPLES, which the Go shaping layer must reproduce glyph for glyph.
"""
import io
import json
import re
import subprocess
import sys
import unicodedata
import zipfile
from collections import defaultdict
from pathlib import Path

import uharfbuzz as hb
from fontTools import subset
from fontTools.ttLib import TTFont
from fontTools.unicodedata import script
from fontTools.ttLib.tables import otTables
from fontTools.varLib import instancer

ROOT = Path(__file__).resolve().parents[1]
CACHE = ROOT / '.local/noto'
OUTPUT = ROOT / 'go/internal/card/fonts.bin'
REFERENCE = ROOT / 'go/internal/card/testdata/shaping.json'
COMMIT = 'd50d12f162efc7bde4ce60f64b03949c56c9f317'
SOURCE = 'https://github.com/google/fonts'

# Kept whole: letters and their combining marks must come from one font.
WHOLE_FIRST = ['notosans']
# Symbols shared by all scripts come from the symbol families, in this order.
SYMBOLS = ['notosans', 'notosanssymbols', 'notosanssymbols2', 'notosansmath', 'notomusic']
# Large or symbol families: keep only the code points they own. The regional
# CJK families add Hangul, Extension A and the plane 2 characters in daily use.
SPARSE_LAST = ['notosanskr', 'notosanstc', 'notosanshk', 'notosansjp', 'notosanssc', 'notosanssymbols',
               'notosanssymbols2', 'notosansmath', 'notomusic', 'notoznamennymusicalnotation',
               'notoserifhentaigana', 'notoseriftangut', 'notoserifkhitansmallscript', 'notosansnushu']
# Alternative designs of scripts that another family already covers.
SKIP = re.compile(r'((?<!kikak)ui$|display|mono|looped|unjoined|eastern|western|todelist|naskharabic|kufiarabic|'
                  r'rashihebrew|emoji|colorhmong|traditionalnushu|nastaliqurdu)')
# Bundled Hangul (assets/fonts/NotoSansKR-Regular.ttf) is Regular; match it, so
# one word never mixes weights. Everything else matches PingFang SC Medium.
WEIGHT = {'notosanskr': 400}


# (family, direction, text): each text is one run of one script.
SAMPLES = [
    ('notosansarabic', 'rtl', 'العربية: مرحبا بالعالم، نهاية السَّلَامُ عَلَيْكُمْ'),
    ('notosansarabic', 'rtl', 'فارسی: می‌خواهم کتاب بخوانم'),
    ('notosansarabic', 'rtl', 'اردو میں ٹھیک ہے'),
    ('notosanshebrew', 'rtl', 'שלום עולם (בדיקה) בְּרֵאשִׁית'),
    ('notosanssyriac', 'rtl', 'ܫܠܡܐ ܠܟܘܢ'),
    ('notosansthaana', 'rtl', 'ދިވެހި'),
    ('notosansnko', 'rtl', 'ߒߞߏ ߞߊ߲ߞߋ߲'),
    ('notosansdevanagari', 'ltr', 'हिन्दी: क्षत्रिय विद्यार्थी कृष्ण श्रीमान'),
    ('notosansbengali', 'ltr', 'বাংলাদেশ স্বাধীনতা যুক্তরাষ্ট্র'),
    ('notosansgurmukhi', 'ltr', 'ਪੰਜਾਬੀ ਗੁਰਮੁਖੀ'),
    ('notosansgujarati', 'ltr', 'સુપ્રભાત ગુજરાતી'),
    ('notosansoriya', 'ltr', 'ପୂର୍ଣ୍ଣିମା ଓଡ଼ିଆ'),
    ('notosanstamil', 'ltr', 'வணக்கம் கொள்கை தமிழ்'),
    ('notosanstelugu', 'ltr', 'క్షమించండి స్త్రీ'),
    ('notosanskannada', 'ltr', 'ಕನ್ನಡ ಸ್ತ್ರೀ ರಾಜ್ಯೋತ್ಸವ'),
    ('notosansmalayalam', 'ltr', 'സ്വാഗതം മലയാളം ക്ഷേത്രം'),
    ('notosanssinhala', 'ltr', 'ශ්‍රී ලංකා සිංහල'),
    ('notosansthai', 'ltr', 'ภาษาไทยที่นี่ น้ำ'),
    ('notosanslao', 'ltr', 'ສະບາຍດີ ນ້ຳ'),
    ('notosansmyanmar', 'ltr', 'မင်္ဂလာပါ မြန်မာ'),
    ('notosanskhmer', 'ltr', 'សួស្តី ខ្មែរ'),
    ('notoseriftibetan', 'ltr', 'བོད་ཡིག བཀྲ་ཤིས་བདེ་ལེགས།'),
    ('notosansmongolian', 'ltr', 'ᠮᠣᠩᠭᠣᠯ ᠪᠢᠴᠢᠭ'),
    ('notosansjavanese', 'ltr', 'ꦲꦏ꧀ꦱꦫꦗꦮ'),
    ('notosans', 'ltr', 'x̄'),
    ('notosans', 'ltr', 'ẍ̤'),
]


def reference(fonts):
    """Shape SAMPLES with HarfBuzz; values are in font units."""
    results = []
    for family, direction, text in SAMPLES:
        text = unicodedata.normalize('NFC', text)
        buffer = hb.Buffer()
        buffer.add_str(text)
        buffer.direction = direction
        buffer.guess_segment_properties()
        buffer.language = 'und'
        hb.shape(hb.Font(hb.Face(fonts[family])), buffer)
        results.append({'font': family, 'rtl': direction == 'rtl', 'text': text, 'glyphs': [
            [info.codepoint, position.x_advance, position.x_offset, position.y_offset]
            for info, position in zip(buffer.glyph_infos, buffer.glyph_positions)]})
    return results


def list_coverage(self, font):
    """Write every Coverage table as a glyph list (format 1), never as ranges.

    go-text/typesetting v0.3.5 stops adding ranges to its lookup filter once one
    of the three masks is full (harfbuzz/set_digest.go, addRange), and then skips
    substitutions for the remaining glyphs: Arabic letters lose their joined forms.
    """
    glyphs = sorted(self.glyphs or [], key=font.getGlyphID)
    self.glyphs, self.Format = glyphs, 1
    return {'GlyphArray': glyphs}


otTables.Coverage.preWrite = list_coverage


def git(*args):
    return subprocess.run(['git', '-C', str(CACHE), *args], check=True, stdout=subprocess.PIPE).stdout


def prepare():
    """Fetch only the tree of the pinned commit; blobs are downloaded on demand."""
    if not (CACHE / 'HEAD').exists():
        CACHE.mkdir(parents=True, exist_ok=True)
        git('init', '-q', '--bare')
        git('remote', 'add', 'origin', SOURCE)
    git('fetch', '-q', '--depth', '1', '--filter=blob:none', 'origin', COMMIT)


def fetch(path):
    target = CACHE / 'files' / COMMIT / path
    if not target.exists():
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(git('show', f'{COMMIT}:{path}'))
    return target


def families():
    found = {}
    for path in git('ls-tree', '-r', '--name-only', COMMIT, 'ofl/').decode().splitlines():
        match = re.fullmatch(r'ofl/(noto[^/]+)/([^/]+\.ttf)', path)
        if not match or '-Italic' in path or SKIP.search(match[1]):
            continue
        if 'wght]' in path or path.endswith('-Regular.ttf'):
            found[match[1]] = match[2]
    # A serif family is a duplicate unless it is the script's only design.
    usable = [name for name in sorted(found)
              if not name.startswith('notoserif') or (name != 'notoserif' and 'notosans' + name[9:] not in found)]
    middle = [name for name in usable if name not in WHOLE_FIRST and name not in SPARSE_LAST]
    return {name: found[name] for name in WHOLE_FIRST + middle + SPARSE_LAST}


def trim_secondary():
    """Drop the Noto Sans SC glyphs that PingFang SC always shadows.

    PingFang comes first in every chain, so the other 29,000 outlines were never
    drawn but took 6 MB of a deployment package that the platform limits. The
    glyphs that remain are unchanged; running this again changes nothing.
    """
    drawn = None
    for name in ('PingFangSC-Medium.ttf', 'PingFangSC-Semibold.ttf'):
        font = TTFont(ROOT / 'assets/fonts' / name)
        glyphs, outlines = font.getBestCmap(), font['glyf']

        def inked_glyph(name):
            box = outlines[name]
            return box.numberOfContours != 0 and box.xMax > box.xMin and box.yMax > box.yMin
        # Noto must keep characters whose glyph there is empty or, like U+25E4,
        # collapsed to a point.
        inked = {c for c, glyph in glyphs.items() if inked_glyph(glyph)}
        drawn = inked if drawn is None else drawn & inked
    path = ROOT / 'assets/fonts/NotoSansSC-Medium.ttf'
    font = TTFont(path, recalcTimestamp=False)
    keep = set(font.getBestCmap()) - drawn
    options = subset.Options()
    options.layout_features = []
    options.name_IDs = ['*']
    options.drop_tables += ['GSUB', 'GPOS', 'GDEF', 'BASE', 'vhea', 'vmtx', 'VORG', 'STAT', 'DSIG']
    options.recalc_timestamp = False
    tool = subset.Subsetter(options)
    tool.populate(unicodes=keep)
    tool.subset(font)
    font.save(path)
    print(f'NotoSansSC-Medium.ttf keeps {len(keep)} characters, {path.stat().st_size / 1024:.0f} KiB', file=sys.stderr)


def coverage(path):
    return set(TTFont(path, lazy=True).getBestCmap())


def assign(available, primary):
    """Give every code point that the primary fonts lack to exactly one family.

    The family covering most of a script owns all it has of that script, so a word
    never mixes designs because an unrelated family happens to contain a few of its
    letters (Noto Sans Grantha, for example, includes some Tamil).
    """
    scripts = defaultdict(set)
    for point in set().union(*available.values()) - primary:
        scripts[script(point)].add(point)
    owned = defaultdict(set)
    shared = [name for name in SYMBOLS if name in available]
    shared += [name for name in available if name not in shared]
    for tag, points in scripts.items():
        candidates = shared
        if tag not in ('Zyyy', 'Zinh', 'Zzzz'):
            size = {name: sum(script(c) == tag for c in found) for name, found in available.items()}
            candidates = sorted(available, key=lambda name: -size[name])
        for name in candidates:
            owned[name] |= points & available[name]
            points = points - available[name]
    return owned


def ranges(points):
    spans = []
    for point in sorted(points):
        if spans and point == spans[-1][1] + 1:
            spans[-1][1] = point
        else:
            spans.append([point, point])
    return ','.join(f'{a:x}' if a == b else f'{a:x}-{b:x}' for a, b in spans)


def build(name, path, keep):
    font = TTFont(path)
    if 'fvar' in font:
        axes = {axis.axisTag: axis.defaultValue for axis in font['fvar'].axes}
        if 'wght' in axes:
            axes['wght'] = WEIGHT.get(name, 500)
        font = instancer.instantiateVariableFont(font, axes)
    options = subset.Options()
    options.hinting = False
    options.notdef_outline = False
    options.name_IDs = [1, 2, 13, 14]
    options.drop_tables += ['STAT', 'meta', 'MATH', 'DSIG', 'vhea', 'vmtx', 'VORG', 'BASE']
    tool = subset.Subsetter(options)
    tool.populate(unicodes=keep)
    tool.subset(font)
    font['head'].modified = font['head'].created
    font.recalcTimestamp = False
    buffer = io.BytesIO()
    font.save(buffer)
    return buffer.getvalue()


def main():
    prepare()
    trim_secondary()
    primary = set()
    for name in ('PingFangSC-Medium.ttf', 'NotoSansSC-Medium.ttf'):
        primary |= coverage(ROOT / 'assets/fonts' / name)
    paths = {name: fetch(f'ofl/{name}/{filename}') for name, filename in families().items()}
    available = {name: coverage(path) for name, path in paths.items()}
    owned = assign(available, primary)
    covered = primary.union(*owned.values())
    index, files = [], []
    for name, path in paths.items():
        own = owned[name]
        if not own:
            continue
        keep = own
        if name in WHOLE_FIRST:
            keep = available[name]
        elif name not in SPARSE_LAST:
            # Script runs also need their own digits, spaces and punctuation, but
            # not another copy of the Latin alphabet.
            keep = own | {c for c in available[name]
                          if c not in primary or not unicodedata.category(chr(c)).startswith('L')}
        data = build(name, path, keep)
        index.append(f'{name} {ranges(own)} {ranges(keep)}')
        files.append((f'{name}.ttf', data))
        files.append((f'OFL/{name}.txt', fetch(f'ofl/{name}/OFL.txt').read_bytes()))
        print(f'{name:36} owns {len(own):6} keeps {len(keep):6} {len(data) / 1024:9.0f} KiB', file=sys.stderr)
    with zipfile.ZipFile(OUTPUT, 'w', zipfile.ZIP_DEFLATED, compresslevel=9) as archive:
        for name, data in [('index.txt', ('\n'.join(index) + '\n').encode()), *files]:
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = 0o644 << 16
            archive.writestr(info, data, compresslevel=9)
    REFERENCE.parent.mkdir(exist_ok=True)
    fonts = {name[:-4]: data for name, data in files if name.endswith('.ttf')}
    REFERENCE.write_text('[\n' + ',\n'.join(json.dumps(item, ensure_ascii=False) for item in reference(fonts)) + '\n]\n')
    assigned = [c for c in range(0x110000) if unicodedata.category(chr(c))[0] not in 'CZ']
    missing = [c for c in assigned if c not in covered]
    ideographs = sum(unicodedata.name(chr(c), '').startswith('CJK UNIFIED') for c in missing)
    print(f'{OUTPUT.stat().st_size / 1e6:.1f} MB; Unicode {unicodedata.unidata_version}: {len(assigned) - len(missing)}'
          f'/{len(assigned)} covered, missing {ideographs} rare ideographs and {len(missing) - ideographs} others', file=sys.stderr)


if __name__ == '__main__':
    main()
