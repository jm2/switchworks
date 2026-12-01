#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Scan the Go binaries in a release's assets with govulncheck's binary mode.

A released binary carries the standard library and the modules it was built
with, so a vulnerability in one is fixed only by rebuilding (with a newer Go in
go.mod, or a newer module) and releasing; main may already be clean. Every
package format is unpacked (.tar.gz, .zip, .deb, .rpm, .pkg.tar.zst): the .rpm
and the Arch package are built on their own, with the distribution's Go.

  build-aux/ci/govulncheck-release.py --tag vX.Y.Z ASSET_DIR > report.md

ASSET_DIR holds the downloaded assets and SHA256SUMS.txt, which must list every
one of them.

Two of govulncheck's limits (v1.10.0) are worked around. It can't tell which
functions a stripped binary (-ldflags=-s -w) contains, so it reports every
vulnerable function of every affected version; a finding counts here only when
its package is linked, which the binary's function names (kept in its pclntab,
stripped or not) show. And it can't compare a Go version with a suffix, such as
the "go1.27.3-X:nodwarf5" of Arch's and Fedora's Go, and then skips the
standard library without a word; each binary is scanned through an extract
whose Go version is cut back to the release it names. Prints a Markdown report. Exit status: 0 no known vulnerability;
3 vulnerabilities (the report's table lists them); 2 the assets couldn't be
checked (a checksum mismatch, nothing to unpack, no Go binary, or govulncheck
failed): no report is better than a wrong one.

Needs govulncheck (or $GOVULNCHECK), bsdtar (or $BSDTAR) and go, which tells Go
binaries from other files, on PATH.
"""
import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

PACKAGES = (".tar.gz", ".tgz", ".zip", ".deb", ".rpm", ".pkg.tar.zst")
# ELF, PE, and the Mach-O magic numbers (32/64-bit, both byte orders, fat).
MAGIC = (b"\x7fELF", b"MZ", b"\xfe\xed\xfa\xce", b"\xfe\xed\xfa\xcf",
         b"\xce\xfa\xed\xfe", b"\xcf\xfa\xed\xfe", b"\xca\xfe\xba\xbe")


# The extract's Go version, and the release it names ("go1.27.3" of "go1.27.3-X:nodwarf5").
GOVERSION = re.compile(r'"goVersion":"((go[0-9]+(?:\.[0-9]+)*)[^"]*)"')


class ScanError(Exception):
    pass


def run(cmd, **kw):
    try:
        return subprocess.run(cmd, capture_output=True, check=False, **kw)
    except OSError as e:
        raise ScanError(f"cannot run {cmd[0]}: {e}") from e


def verify(assets, names):
    sums = assets / "SHA256SUMS.txt"
    if not sums.is_file():
        raise ScanError(f"no SHA256SUMS.txt in {assets}")
    listed = {}
    for line in sums.read_text().splitlines():
        if line.strip():
            digest, name = line.split(maxsplit=1)
            listed[name.lstrip("*")] = digest.lower()
    for name in names:
        if name not in listed:
            raise ScanError(f"{name} is not in SHA256SUMS.txt")
        h = hashlib.sha256()
        with open(assets / name, "rb") as f:
            for block in iter(lambda: f.read(1 << 20), b""):
                h.update(block)
        if h.hexdigest() != listed[name]:
            raise ScanError(f"{name} does not match SHA256SUMS.txt")


def unpack(bsdtar, package, into):
    into.mkdir(parents=True)
    if package.name.endswith(".deb"):
        # A .deb is an ar archive; the files are in its data.tar member.
        data = run([bsdtar, "-xOf", str(package), "data.tar.*"])
        if data.returncode != 0 or not data.stdout:
            raise ScanError(f"cannot read the data of {package.name}: {data.stderr.decode().strip()}")
        r = run([bsdtar, "-xf", "-", "-C", str(into)], input=data.stdout)
    else:
        r = run([bsdtar, "-xf", str(package), "-C", str(into)])
    if r.returncode != 0:
        raise ScanError(f"cannot unpack {package.name}: {r.stderr.decode().strip()}")


def go_binaries(root):
    for path in sorted(root.rglob("*")):
        if path.is_symlink() or not path.is_file():
            continue
        with open(path, "rb") as f:
            head = f.read(4)
        if not head.startswith(MAGIC):
            continue
        # `go version FILE` prints "FILE: goX.Y.Z" for a Go binary; for another
        # executable it says why on stderr, and still exits 0.
        r = run(["go", "version", str(path)])
        if r.returncode == 0 and r.stdout.decode().startswith(f"{path}: go"):
            yield path


def json_stream(text):
    decoder, i = json.JSONDecoder(), 0
    while True:
        while i < len(text) and text[i].isspace():
            i += 1
        if i == len(text):
            return
        obj, i = decoder.raw_decode(text, i)
        yield obj


def linked(data, package):
    # A linked package's functions are named "path.Func" in the pclntab, with
    # the dots of the path's last element escaped ("gopkg.in/yaml%2ev3.Marshal").
    head, slash, last = package.rpartition("/")
    names = {package, head + slash + last.replace(".", "%2e")}
    return any((name + ".").encode() in data for name in names)


def scan(govulncheck, binary, work):
    ext = run([govulncheck, "-mode=extract", str(binary)])
    if ext.returncode != 0:
        raise ScanError(f"govulncheck can't read {binary.name}: {ext.stderr.decode().strip()}")
    text = ext.stdout.decode()
    match = GOVERSION.search(text)
    if not match:
        raise ScanError(f"no Go release version in {binary.name}")
    blob = work / "extract.json"
    blob.write_text(GOVERSION.sub(lambda m: f'"goVersion":"{m.group(2)}"', text, count=1))
    r = run([govulncheck, "-mode=binary", "-format=json", str(blob)])
    if r.returncode != 0:
        raise ScanError(f"govulncheck failed on {binary.name}: {r.stderr.decode().strip()}")
    data = binary.read_bytes()
    summaries, found = {}, set()
    for msg in json_stream(r.stdout.decode()):
        if "osv" in msg:
            summaries[msg["osv"]["id"]] = msg["osv"].get("summary") or msg["osv"].get("details", "")
        finding = msg.get("finding")
        if not finding or not finding.get("trace"):
            continue
        frame = finding["trace"][0]
        # Symbol-level findings (govulncheck's verdict, and its exit status in text
        # mode) in a package the binary links.
        if not frame.get("function") or not linked(data, frame.get("package", "")):
            continue
        found.add((finding["osv"], frame.get("module", ""), frame.get("version", ""),
                   finding.get("fixed_version", ""), frame.get("package", "")))
    return match.group(1), summaries, found


def show(module, version):
    if not version:
        return "none"
    return "go" + version.lstrip("v") if module == "stdlib" else version


def cell(text):
    return " ".join(text.split()).replace("|", "\\|")


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--tag", required=True, help="the release's tag, for the report")
    ap.add_argument("assets", type=Path)
    args = ap.parse_args()
    govulncheck = os.environ.get("GOVULNCHECK", "govulncheck")
    bsdtar = os.environ.get("BSDTAR", "bsdtar")
    try:
        names = sorted(p.name for p in args.assets.iterdir()
                       if p.is_file() and p.name.endswith(PACKAGES))
        if not names:
            raise ScanError(f"no packages to unpack in {args.assets}")
        verify(args.assets, names)
        rows, summaries, binaries, built = {}, {}, 0, {}
        with tempfile.TemporaryDirectory() as tmp:
            for name in names:
                unpack(bsdtar, args.assets / name, Path(tmp) / name)
                for binary in go_binaries(Path(tmp) / name):
                    binaries += 1
                    built_with, found_summaries, found = scan(govulncheck, binary, Path(tmp))
                    built[built_with] = built.get(built_with, 0) + 1
                    summaries.update(found_summaries)
                    for osv, module, version, fixed, package in found:
                        row = rows.setdefault((osv, module, version, fixed),
                                              {"packages": set(), "assets": set()})
                        row["packages"].add(package)
                        row["assets"].add(name)
        if binaries == 0:
            raise ScanError(f"no Go binaries in {', '.join(names)}")
    except ScanError as e:
        print(f"govulncheck-release: {e}", file=sys.stderr)
        return 2
    print(f"Scanned {binaries} Go binaries in the {len(names)} packages of {args.tag}, built with "
          + ", ".join(f"{v} ({n})" for v, n in sorted(built.items())) + ".")
    print()
    if not rows:
        print("No known vulnerabilities.")
        return 0
    print("| Advisory | Summary | Module (packages) | In the release | Fixed in | Release assets |")
    print("|---|---|---|---|---|---|")
    for (osv, module, version, fixed), row in sorted(rows.items()):
        packages = ", ".join(f"`{p}`" for p in sorted(row["packages"]))
        print(f"| `{osv}` | {cell(summaries.get(osv, ''))} | `{module}` ({packages}) "
              f"| {show(module, version)} | {show(module, fixed)} "
              f"| {', '.join(f'`{a}`' for a in sorted(row['assets']))} |")
    return 3


if __name__ == "__main__":
    sys.exit(main())
