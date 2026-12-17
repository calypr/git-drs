#!/usr/bin/env python3
"""Install a complete SHA-256 mapping for a project created by setup.py."""

import argparse
import base64
import csv
import hashlib
import os
from pathlib import Path
import re
import subprocess
import tempfile


def rows(filename, required):
    with filename.open(encoding="utf-8-sig", newline="") as stream:
        reader = csv.DictReader(stream, delimiter="\t", strict=True)
        names = reader.fieldnames or []
        if len(set(names)) != len(names) or not required.issubset(names):
            raise ValueError(f"expected unique columns including {', '.join(sorted(required))}")
        for row in reader:
            if None in row or None in row.values():
                raise ValueError(f"wrong number of fields on line {reader.line_num}")
            yield row


def read_checksums(filename):
    result = {}
    for n, row in enumerate(rows(filename, {"sha256", "drs_uri"}), 2):
        digest = row["sha256"].strip().lower().removeprefix("sha256:")
        uri = row["drs_uri"]
        if not re.fullmatch("[0-9a-f]{64}", digest) or not uri:
            raise ValueError(f"invalid checksum mapping on line {n}")
        if result.setdefault(uri, digest) != digest:
            raise ValueError(f"conflicting checksums on line {n}")
    return result


def hash_payload(root, row, n):
    path = (root / row["path"]).resolve()
    if not path.is_relative_to(root) or not path.is_file():
        raise ValueError(f"missing or unsafe payload for row {n}")
    if path.stat().st_size != int(row["size"]):
        raise ValueError(f"size mismatch for row {n} (still a pointer?)")
    sha = hashlib.sha256()
    md5 = hashlib.md5(usedforsecurity=False)
    with path.open("rb") as stream:
        while chunk := stream.read(1024 * 1024):
            sha.update(chunk)
            md5.update(chunk)
    if base64.b64encode(md5.digest()).decode() != row["md5_hash"]:
        raise ValueError(f"MD5 mismatch for row {n}")
    return sha.hexdigest()


def install(project, payloads, checksums):
    private = project / ".git/drs"
    refs = rows(private / "terra.tsv", {"drs_uri", "path", "size", "md5_hash"})
    known = read_checksums(checksums) if checksums else {}
    root = (payloads or project).resolve()
    with tempfile.TemporaryDirectory(dir=private) as tmp:
        mapping = Path(tmp) / "sha256.tsv"
        with mapping.open("w", newline="", encoding="utf-8") as out:
            writer = csv.writer(out, delimiter="\t", lineterminator="\n")
            writer.writerow(["sha256", "drs_uri"])
            count = 0
            for n, row in enumerate(refs, 2):
                uri = row["drs_uri"]
                digest = known.get(uri) if checksums else hash_payload(root, row, n)
                if not digest:
                    raise ValueError(f"no SHA-256 for row {n}")
                writer.writerow([digest, uri])
                count += 1
        subprocess.run(["git", "drs", "lookup", "install", "--remote", "anvil",
                        str(mapping.absolute())], cwd=project, check=True)
        mapping.replace(private / "sha256.tsv")
    print(f"Installed {count} mapping(s) for anvil. Table: .git/drs/sha256.tsv")


def sources(parser):
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--payloads", type=Path, help="local files under their inventory paths")
    group.add_argument("--checksums", type=Path, help="trusted TSV with drs_uri and sha256")
    return group


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("project", type=Path)
    sources(parser)
    args = parser.parse_args()
    try:
        install(args.project, args.payloads, args.checksums)
    except (ValueError, OSError, csv.Error, subprocess.CalledProcessError) as exc:
        parser.error(str(exc))
