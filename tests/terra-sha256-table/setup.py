#!/usr/bin/env python3
"""Create a new Terra git-drs project from file_inventory.tsv."""

import argparse
import base64
import csv
from itertools import islice
import os
from pathlib import Path
import re
import subprocess

from install_table import install, rows, sources


def inventory(filename, limit, columns=None):
    selected = []
    paths = set()
    required = ("drs_uri", "path", "size", "md5_hash")
    for n, row in enumerate(islice(rows(filename, required, columns), limit), 2):
        uri, path = row["drs_uri"], row["path"]
        if not re.fullmatch(r"drs://drs\.anv0:[A-Za-z0-9_-][A-Za-z0-9_.-]*", uri):
            raise ValueError(f"invalid AnVIL DRS URI on row {n}")
        if any(not re.fullmatch(r"[A-Za-z0-9_-][A-Za-z0-9_.-]*", p) for p in path.split("/")):
            raise ValueError(f"unsafe inventory path on row {n}")
        if path.casefold() in paths:
            raise ValueError(f"duplicate inventory path on row {n}")
        paths.add(path.casefold())
        size = row["size"]
        if not size.isdecimal() or int(size) > 2**63 - 1:
            raise ValueError(f"invalid size on row {n}")
        if len(base64.b64decode(row["md5_hash"], validate=True)) != 16:
            raise ValueError(f"invalid MD5 on row {n}")
        selected.append((uri, path, int(size), row["md5_hash"]))
    if not selected:
        raise ValueError("no inventory rows selected")
    return selected


def setup(args):
    columns = {"drs_uri": args.uri_column, "path": args.path_column,
               "size": args.size_column, "md5_hash": args.md5_column}
    entries = inventory(args.inventory, args.limit, columns)
    project = args.project
    project.mkdir(mode=0o700)

    def git(*command):
        subprocess.run(["git", *command], cwd=project, check=True)

    git("init", "-q")
    # Check the installed CLI before staging thousands of files or downloading data.
    subprocess.run(["git", "drs", "lookup", "install", "--help"], cwd=project,
                   stdout=subprocess.DEVNULL, check=True)
    git("drs", "remote", "add", "anvil", "terra", "--checkout", "pointers",
        "--hub-endpoint", "https://drshub.dsde-prod.broadinstitute.org")
    git("config", "--local", "drs.remote.anvil.drs-prefix", "drs.anv0")
    with (project / ".git/drs/terra.tsv").open("x", newline="", encoding="utf-8") as out:
        writer = csv.writer(out, delimiter="\t", lineterminator="\n")
        writer.writerow(["drs_uri", "path", "size", "md5_hash"])
        writer.writerows(entries)

    paths = [path for _, path, _, _ in entries]
    with (project / ".gitattributes").open("x") as attrs:
        for path in paths:
            attrs.write(f"/{path} filter=drs diff=drs merge=drs -text drs=ro\n")
    for uri, path, size, _ in entries:
        dest = project / path
        dest.parent.mkdir(parents=True, exist_ok=True)
        with dest.open("x") as pointer:
            pointer.write(f"version https://calypr.github.io/spec/v1\noid {uri}\nsize {size}\n")
    # Feed exact paths on stdin so large inventories fit within OS argument limits.
    subprocess.run(["git", "add", "--pathspec-from-file=-", "--pathspec-file-nul"],
                   input="\0".join([".gitattributes", *paths]), text=True, cwd=project, check=True)
    print(f"Staged {len(entries)} URI pointers ({sum(e[2] for e in entries):,} payload bytes).", flush=True)
    if args.pull:
        git("drs", "pull", "anvil")
    if args.pull or args.payloads or args.checksums:
        install(project, args.payloads, args.checksums,
                checksum_uri_column=args.checksum_uri_column, sha256_column=args.sha256_column)
    else:
        print("No SHA-256 in the inventory. No table installed. Run install_table.py with payloads or checksums.")


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("project", type=Path, help="new directory, must not exist")
    parser.add_argument("--inventory", type=Path, default=Path(__file__).with_name("file_inventory.tsv"))
    parser.add_argument("--uri-column", help="DRS URI header in the inventory")
    parser.add_argument("--path-column", help="destination path header in the inventory")
    parser.add_argument("--size-column", help="byte count header in the inventory")
    parser.add_argument("--md5-column", help="base64 MD5 header in the inventory")
    parser.add_argument("--limit", type=int, help="select the first N inventory rows")
    sources(parser).add_argument("--pull", action="store_true", help="download selected files from Terra and hash them")
    args = parser.parse_args()
    if args.limit is not None and args.limit < 1:
        parser.error("--limit must be positive")
    try:
        setup(args)
    except (ValueError, OSError, csv.Error, subprocess.CalledProcessError) as exc:
        parser.error(str(exc))
