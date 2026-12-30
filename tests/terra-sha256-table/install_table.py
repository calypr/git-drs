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


ALIASES = {
    "drs_uri": ("file_ref", "drs_uri", "object_uri"),
    "path": ("path", "file_path"),
    "size": ("size_in_bytes", "size"),
    "md5_hash": ("md5_hash", "md5"),
    "sha256": ("sha256", "sha-256", "sha256_hash"),
}


def rows(filename, required, columns=None):
    with filename.open(encoding="utf-8-sig", newline="") as stream:
        reader = csv.DictReader(stream, delimiter="\t", strict=True)
        names = reader.fieldnames or []
        headers = {name.strip().casefold(): name for name in names}
        if len(headers) != len(names):
            raise ValueError("duplicate TSV headers after trimming and ignoring case")
        selected = {}
        for role in required:
            override = (columns or {}).get(role)
            if override is not None:
                if not override.strip() or override not in names:
                    raise ValueError(f"unknown {role} column {override!r}")
                name = override
            else:
                matches = [headers[key] for key in ALIASES[role] if key in headers]
                # Terra exports use uri for GCS alongside a dedicated DRS file_ref.
                if role == "drs_uri" and not matches and "uri" in headers:
                    matches = [headers["uri"]]
                if len(matches) != 1:
                    reason = "ambiguous" if matches else "missing"
                    flag = {"drs_uri": "uri", "md5_hash": "md5"}.get(role, role)
                    if role == "drs_uri" and "sha256" in required:
                        flag = "checksum-uri"
                    raise ValueError(f"{reason} {role} column. Specify --{flag}-column")
                name = matches[0]
            if name in selected.values():
                raise ValueError(f"column {name!r} selected for multiple roles")
            selected[role] = name
        for row in reader:
            if None in row or None in row.values():
                raise ValueError(f"wrong number of fields on line {reader.line_num}")
            yield {role: row[name] for role, name in selected.items()}


def read_checksums(filename, columns=None):
    result = {}
    for n, row in enumerate(rows(filename, ("drs_uri", "sha256"), columns), 2):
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


def install(project, payloads, checksums, *, checksum_uri_column=None, sha256_column=None):
    private = project / ".git/drs"
    refs = rows(private / "terra.tsv", {"drs_uri", "path", "size", "md5_hash"})
    columns = {"drs_uri": checksum_uri_column, "sha256": sha256_column}
    known = read_checksums(checksums, columns) if checksums else {}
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
    parser.add_argument("--checksum-uri-column", help="DRS URI header in --checksums")
    parser.add_argument("--sha256-column", help="SHA-256 header in --checksums")
    return group


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("project", type=Path)
    sources(parser)
    args = parser.parse_args()
    try:
        install(args.project, args.payloads, args.checksums,
                checksum_uri_column=args.checksum_uri_column, sha256_column=args.sha256_column)
    except (ValueError, OSError, csv.Error, subprocess.CalledProcessError) as exc:
        parser.error(str(exc))
