#!/usr/bin/env python3
"""Check the Gorilla and Chimp encoders' compiler output for an inlined, barrier-free bit-spill hot path.

Usage:
    check_encoder_hotpath.py check gorilla SOURCE M_OUTPUT S_OUTPUT
    check_encoder_hotpath.py check chimp SOURCE M_OUTPUT S_OUTPUT CALLER_SOURCE CALLER_M_OUTPUT
    check_encoder_hotpath.py selftest

check reads the -gcflags=-m and -gcflags=-S output of one encoder package (scripts/check-encoder-hotpath.sh produces them)
and requires that:
  - every e.appendBits call in SOURCE is reported as inlined, matched by line and column;
  - the assembly holds the bodies of appendBits, writeValue, Write and WriteSlice,
    and for Chimp also chimpEncodeRun and chimpEncodeKernel, which WriteSlice encodes through,
    chimpEncodeDrain, which encodes the values Write keeps waiting, and writeSlow, which holds Write's slow path;
  - appendBits and writeValue call no gcWriteBarrier;
  - Write and WriteSlice, and Chimp's chimpEncodeRun, chimpEncodeKernel, chimpEncodeDrain and writeSlow,
    call gcWriteBarrier only from ByteBuffer.Grow (byte_buffer_pool.go).
For Chimp it also reads the blob package's source (CALLER_SOURCE, blob/numeric_encoder.go) and its -gcflags=-m output,
and requires that (*NumericChimpEncoder).Write is reported as inlinable,
and that every e.chimpEnc.Write call in NumericEncoder.AddDataPoint is reported as inlined, matched by line and column:
a report at any other call does not count, and AddDataPoint without such a call fails.
Only instruction records count; relocation records ("rel ... gcWriteBarrier") repeat them without a source position.
"""
import re
import sys

ENCODER_TYPES = {'gorilla': 'NumericGorillaEncoder', 'chimp': 'NumericChimpEncoder'}
REQUIRED_FUNCS = ('appendBits', 'writeValue', 'Write', 'WriteSlice')
NO_BARRIER_FUNCS = ('appendBits', 'writeValue')
GROW_ONLY_FUNCS = ('Write', 'WriteSlice')
# Methods a codec encodes values through besides those above: they must exist and are held to the Grow-only rule.
CODEC_GROW_ONLY_FUNCS = {'gorilla': (), 'chimp': ('chimpEncodeRun', 'chimpEncodeKernel', 'chimpEncodeDrain', 'writeSlow')}
# A codec whose Write a caller calls by type, so that it is inlined: (the caller's function, the call).
DIRECT_CALLS = {'chimp': ('func (e *NumericEncoder) AddDataPoint(', r'\be\.chimpEnc\.Write\(', 'e.chimpEnc.Write')}
GROW_FILE = 'byte_buffer_pool.go'

# A text symbol header: "<pkg>.(*Type).Method STEXT ...".
STEXT = re.compile(r'^(\S+) STEXT\b')
# An instruction record: "\t0x004b 00075 (<file>:<line>)\tCALL\truntime.gcWriteBarrier2(SB)"; <file> may hold spaces.
BARRIER = re.compile(r'^\s+0x[0-9a-f]+\s+\d+\s+\((.*):(\d+)\)\s+CALL\s+runtime\.gcWriteBarrier\w*\(SB\)')


def call_sites(source_lines, call=r'\be\.appendBits\(', func=None):
    """(line, column) of the '(' of each call matching the pattern call, 1-based, columns in bytes as the compiler reports them.

    With func, only the calls inside the function whose line starts with func count:
    from that line to the first line that is a closing brace alone.
    """
    sites, inside = set(), func is None
    for lineno, line in enumerate(source_lines, 1):
        if func is not None:
            if line.startswith(func):
                inside = True
            elif inside and line.rstrip('\n') == '}':
                break
        if not inside or line.lstrip().startswith('//'):
            continue
        for m in re.finditer(call, line):
            sites.add((lineno, len(line[:m.end() - 1].encode()) + 1))
    return sites


def inlined_sites(m_lines, source, typ):
    pat = re.compile(rf'(?:^|/){re.escape(source)}:(\d+):(\d+): inlining call to \(\*{typ}\)\.appendBits\b')
    sites = set()
    for line in m_lines:
        m = pat.search(line)
        if m:
            sites.add((int(m.group(1)), int(m.group(2))))
    return sites


def method_of(symbol, typ):
    """The method name when symbol is a method of typ (pointer or value receiver), else None."""
    m = re.search(rf'\.\(\*?{typ}\)\.(\w+)$', symbol)
    return m.group(1) if m else None


def barrier_sites(s_lines, typ):
    """({method: [file:line, ...]}, set of methods seen) for typ's methods in the assembly."""
    sites, seen, method = {}, set(), None
    for line in s_lines:
        m = STEXT.match(line)
        if m:
            method = method_of(m.group(1), typ)
            if method:
                seen.add(method)
            continue
        if method is None:
            continue
        b = BARRIER.match(line)
        if b:
            sites.setdefault(method, []).append(f'{b.group(1).rsplit("/", 1)[-1]}:{b.group(2)}')
    return sites, seen


def direct_call_fails(codec, source, m_lines, caller):
    """The failures of the rule that the codec's Write is inlinable and inlined at its caller's direct call."""
    typ = ENCODER_TYPES[codec]
    if caller is None:
        return [f'no caller source and -m output given for {codec}']
    caller_source, caller_lines, caller_m_lines = caller
    func, call, call_name = DIRECT_CALLS[codec]
    fails = []
    inlinable = re.compile(rf'(?:^|/){re.escape(source)}:\d+:\d+: can inline \(\*{typ}\)\.Write\b')
    if not any(inlinable.search(line) for line in m_lines):
        fails.append(f'(*{typ}).Write is not reported as inlinable')
    calls = call_sites(caller_lines, call, func)
    if not calls:
        fails.append(f'no {call_name} call found in {func}...) in {caller_source}')
    pat = re.compile(rf'(?:^|/){re.escape(caller_source)}:(\d+):(\d+): inlining call to {codec}\.\(\*{typ}\)\.Write\b')
    inlined = {(int(m.group(1)), int(m.group(2))) for m in map(pat.search, caller_m_lines) if m}
    missing = calls - inlined
    if missing:
        fails.append(f'(*{typ}).Write not inlined at {caller_source} line:column {sorted(missing)}')
    return fails


def check(codec, source, source_lines, m_lines, s_lines, caller=None):
    """The list of failures for one encoder; empty when the hot path is inlined and barrier-free.

    caller is (source, source lines, -m lines) of the package that calls the codec's Write directly, for a codec in DIRECT_CALLS.
    """
    typ = ENCODER_TYPES[codec]
    fails = []
    if codec in DIRECT_CALLS:
        fails += direct_call_fails(codec, source, m_lines, caller)
    calls = call_sites(source_lines)
    if not calls:
        fails.append(f'no e.appendBits calls found in {source}')
    missing = calls - inlined_sites(m_lines, source, typ)
    if missing:
        fails.append(f'appendBits not inlined at {source} line:column {sorted(missing)}')
    sites, seen = barrier_sites(s_lines, typ)
    for name in REQUIRED_FUNCS + CODEC_GROW_ONLY_FUNCS[codec]:
        if name not in seen:
            fails.append(f'no assembly for (*{typ}).{name}')
    for name in NO_BARRIER_FUNCS:
        for where in sites.get(name, []):
            fails.append(f'{name} calls gcWriteBarrier at {where}')
    for name in GROW_ONLY_FUNCS + CODEC_GROW_ONLY_FUNCS[codec]:
        for where in sites.get(name, []):
            if not where.startswith(GROW_FILE + ':'):
                fails.append(f'{name} calls gcWriteBarrier outside Grow at {where}')
    return fails, len(calls)


def selftest():
    """Parser fixtures: each case is (description, source, -m lines, -S lines, expect pass)."""
    src = 'x/gorilla.go'
    source = ['func (e *NumericGorillaEncoder) Write(v float64) {\n', '\te.appendBits(1, 2); e.appendBits(3, 4)\n',
              '\t// e.appendBits(5, 6)\n']
    m_ok = [f'{src}:2:14: inlining call to (*NumericGorillaEncoder).appendBits\n',
            f'{src}:2:34: inlining call to (*NumericGorillaEncoder).appendBits\n']
    pkg = 'github.com/arloliu/mebo/internal/encoding/value/gorilla'

    def asm(*bodies):
        out = []
        for name, records in bodies:
            out.append(f'{pkg}.(*NumericGorillaEncoder).{name} STEXT size=10 args=0x8 locals=0x0\n')
            out.extend(records)
        return out

    def wb(path, line):
        return f'\t0x0010 00016 ({path}:{line})\tCALL\truntime.gcWriteBarrier2(SB)\n'

    rel = '\trel 17+4 t=R_CALL runtime.gcWriteBarrier2+0\n'
    clean = [(n, []) for n in REQUIRED_FUNCS]
    grow = [('Write', [wb('/r/internal/pool/byte_buffer_pool.go', 130), rel])] + [(n, []) for n in REQUIRED_FUNCS[:2]] + \
        [('WriteSlice', [])]
    cases = [
        ('clean', m_ok, asm(*clean), True),
        ('Grow barrier and relocation record allowed in Write', m_ok, asm(*grow), True),
        ('empty assembly', m_ok, [], False),
        ('missing writeValue body', m_ok, asm(*[(n, []) for n in REQUIRED_FUNCS if n != 'writeValue']), False),
        ('one call not inlined', m_ok[:1], asm(*clean), False),
        ('barrier in appendBits', m_ok, asm(('appendBits', [wb('/r/gorilla.go', 9)]), *clean[1:]), False),
        ('autogenerated barrier in Write', m_ok, asm(('Write', [wb('<autogenerated>', 1)]), *clean[:2], ('WriteSlice', [])),
         False),
        ('codec path with spaces in WriteSlice', m_ok,
         asm(*clean[:3], ('WriteSlice', [wb('/my repo/value/gorilla.go', 315)])), False),
    ]
    bad = []
    for name, m_lines, s_lines, want in cases:
        fails, _ = check('gorilla', src, source, m_lines, s_lines)
        if (not fails) != want:
            bad.append(f'{name}: want {"pass" if want else "fail"}, got {fails or "pass"}')
    chimp_cases = chimp_fixtures()
    for name, m_lines, s_lines, caller, want in chimp_cases:
        fails, _ = check('chimp', CHIMP_SRC, CHIMP_SOURCE, m_lines, s_lines, caller)
        if (not fails) != want:
            bad.append(f'chimp {name}: want {"pass" if want else "fail"}, got {fails or "pass"}')
    if call_sites(source) != {(2, 14), (2, 34)}:
        bad.append(f'call_sites: got {sorted(call_sites(source))}')
    func, call, _ = DIRECT_CALLS['chimp']
    if call_sites(CALLER_SOURCE, call, func) != {(6, 19)}:
        bad.append(f'call_sites in AddDataPoint: got {sorted(call_sites(CALLER_SOURCE, call, func))}')
    for b in bad:
        print(f'FAIL selftest: {b}')
    if bad:
        sys.exit(1)
    print(f'ok   selftest: {len(cases) + len(chimp_cases)} parser fixtures')


CHIMP_SRC = 'x/chimp.go'
CHIMP_SOURCE = ['func (e *NumericChimpEncoder) Write(v float64) {\n', '\te.appendBits(1, 2)\n']
CALLER_SRC = 'x/blob/numeric_encoder.go'
CALLER_SOURCE = [
    'func (e *NumericEncoder) other() {\n', '\te.chimpEnc.Write(1)\n', '}\n',
    'func (e *NumericEncoder) AddDataPoint(timestamp int64, value float64, tag string) error {\n',
    '\tif e.chimpEnc != nil {\n', '\t\te.chimpEnc.Write(value)\n', '\t}\n', '}\n',
    'func (e *NumericEncoder) after() {\n', '\te.chimpEnc.Write(2)\n', '}\n',
]


def chimp_fixtures():
    """Chimp's fixtures for the methods it adds: (description, -m lines, -S lines, caller, expect pass)."""
    can_inline = f'{CHIMP_SRC}:1:33: can inline (*NumericChimpEncoder).Write\n'
    m_ok = [f'{CHIMP_SRC}:2:14: inlining call to (*NumericChimpEncoder).appendBits\n', can_inline]
    at_call = f'{CALLER_SRC}:6:19: inlining call to chimp.(*NumericChimpEncoder).Write\n'
    elsewhere = [f'{CALLER_SRC}:2:17: inlining call to chimp.(*NumericChimpEncoder).Write\n',
                 f'{CALLER_SRC}:10:17: inlining call to chimp.(*NumericChimpEncoder).Write\n']

    def caller(m_lines, lines=None):
        return CALLER_SRC, lines or CALLER_SOURCE, m_lines

    ok = caller([at_call])
    pkg = 'github.com/arloliu/mebo/internal/encoding/value/chimp'
    funcs = REQUIRED_FUNCS + CODEC_GROW_ONLY_FUNCS['chimp']

    def asm(records_of):
        out = []
        for name in funcs:
            if name in records_of and records_of[name] is None:
                continue
            out.append(f'{pkg}.(*NumericChimpEncoder).{name} STEXT size=10 args=0x8 locals=0x0\n')
            out.extend(records_of.get(name) or [])
        return out

    def wb(path, line):
        return f'\t0x0010 00016 ({path}:{line})\tCALL\truntime.gcWriteBarrier2(SB)\n'

    cases = [
        ('clean', m_ok, asm({}), ok, True),
        ('-m=2 wording of can inline', m_ok[:1] + [can_inline.rstrip('\n') + ' with cost 78 as: method(...)\n'], asm({}), ok,
         True),
        ('Write not reported as inlinable', m_ok[:1], asm({}), ok, False),
        ('only WriteSlice reported as inlinable', m_ok[:1] + [can_inline.replace(').Write', ').WriteSlice')], asm({}), ok,
         False),
        ('can inline without the report at the call in AddDataPoint', m_ok, asm({}), caller([]), False),
        ('a report at other calls alone', m_ok, asm({}), caller(elsewhere), False),
        ('the call in AddDataPoint reported at another column', m_ok, asm({}), caller([at_call.replace(':6:19:', ':6:18:')]),
         False),
        ('AddDataPoint without the call', m_ok, asm({}),
         caller([at_call], [line.replace('e.chimpEnc.Write(value)', 'e.valEncoder.Write(value)') for line in CALLER_SOURCE]),
         False),
        ('no caller output given', m_ok, asm({}), None, False),
        ('barrier in writeSlow from <autogenerated>', m_ok, asm({'writeSlow': [wb('<autogenerated>', 1)]}), ok, False),
    ]
    for name in CODEC_GROW_ONLY_FUNCS['chimp']:
        cases += [
            (f'Grow barrier allowed in {name}', m_ok, asm({name: [wb('/r/internal/pool/byte_buffer_pool.go', 130)]}), ok, True),
            (f'no assembly for {name}', m_ok, asm({name: None}), ok, False),
            (f'barrier in {name} from chimp.go', m_ok, asm({name: [wb('/r/value/chimp/chimp.go', 300)]}), ok, False),
            (f'barrier in {name} from chimp_encsimd_amd64.go', m_ok,
             asm({name: [wb('/r/value/chimp/chimp_encsimd_amd64.go', 70)]}), ok, False),
        ]
    return cases


def main(argv):
    if argv[1:] == ['selftest']:
        selftest()
        return
    if len(argv) < 3 or argv[1] != 'check' or argv[2] not in ENCODER_TYPES or len(argv) != (8 if argv[2] in DIRECT_CALLS else 6):
        sys.exit(__doc__)
    codec, source, mfile, sfile = argv[2:6]
    with open(source) as f:
        source_lines = f.readlines()
    with open(mfile) as f:
        m_lines = f.readlines()
    with open(sfile) as f:
        s_lines = f.readlines()
    caller = None
    if codec in DIRECT_CALLS:
        caller_source, caller_mfile = argv[6:]
        with open(caller_source) as f:
            caller_lines = f.readlines()
        with open(caller_mfile) as f:
            caller = (caller_source, caller_lines, f.readlines())
    fails, ncalls = check(codec, source, source_lines, m_lines, s_lines, caller)
    for f in fails:
        print(f'FAIL {codec}: {f}')
    if fails:
        sys.exit(1)
    direct = f'; Write inlined at {caller[0]}' if caller else ''
    print(f'ok   {codec}: appendBits inlined at {ncalls} call sites; no spill write barrier{direct}')


if __name__ == '__main__':
    main(sys.argv)
