#!/usr/bin/env python3
"""Compare first-seen timestamps for committed bundles across two nodes."""

import argparse
import json
import os
import re
import statistics
import tempfile
import time
from datetime import datetime
from pathlib import Path
from urllib.parse import urlencode
from urllib.request import Request, urlopen

SECOND = 1_000_000_000
MARKER = "bundle_inclusion "


def timestamp_ns(text):
    match = re.fullmatch(
        r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?(?:Z)?", text
    )
    if not match:
        raise ValueError(f"invalid UTC timestamp: {text}")
    whole, fraction = match.groups()
    return int(datetime.fromisoformat(whole + "+00:00").timestamp()) * SECOND + int(
        (fraction or "").ljust(9, "0")
    )


def tsv_records(paths):
    for path in paths:
        with path.open() as source:
            for line in source:
                hash_, timestamp = line.rstrip("\n").split("\t")
                if not hash_ or hash_ == "null":
                    raise ValueError(f"{path}: missing bundle hash")
                yield hash_, timestamp_ns(timestamp)


def file_sightings(paths, committed, start, end):
    seen = {}
    earliest, latest = end, start
    for hash_, timestamp in tsv_records(paths):
        earliest = min(earliest, timestamp)
        latest = max(latest, timestamp)
        block = committed.get(hash_)
        if block is not None and block - 120 * SECOND <= timestamp <= block + 30 * SECOND:
            seen[hash_] = min(seen.get(hash_, timestamp), timestamp)
    if earliest > start or latest < end:
        raise ValueError("both mempool captures must cover the two-minute lookback and 30-second grace")
    return {(hash_, block): seen.get(hash_, 0) for hash_, block in committed.items()}


def compare(reference, candidate):
    common = reference.keys() & candidate.keys()
    shared = [
        reference[key] - candidate[key]
        for key in common
        if reference[key] and candidate[key]
    ]
    result = {
        "reference_bundles": len(reference),
        "candidate_bundles": len(candidate),
        "shared_commit_records": len(common),
        "paired_bundles": len(shared),
    }
    cohort = reference.keys() | candidate.keys()
    if cohort:
        result["shared_commit_ratio"] = len(common) / len(cohort)
    if common:
        result["paired_ratio"] = len(shared) / len(common)
    if shared:
        result["lead_seconds"] = statistics.median(shared) / SECOND
        result["candidate_first_ratio"] = sum(delta > 0 for delta in shared) / len(shared)
        result["reference_first_ratio"] = sum(delta < 0 for delta in shared) / len(shared)
        result["tie_ratio"] = sum(delta == 0 for delta in shared) / len(shared)
    return result


def loki_lines(args, selector, start, end):
    limit = 1000
    params = urlencode(
        {"query": selector + ' |= "' + MARKER + '"', "start": start, "end": end,
         "direction": "forward", "limit": limit}
    )
    headers = {}
    if authorization := os.environ.get("LOKI_AUTHORIZATION"):
        headers["Authorization"] = authorization
    if tenant := os.environ.get("LOKI_TENANT"):
        headers["X-Scope-OrgID"] = tenant
    url = args.loki_url.rstrip("/") + "/loki/api/v1/query_range?" + params
    with urlopen(Request(url, headers=headers), timeout=20) as response:
        payload = json.load(response)
    if payload.get("status") != "success" or payload["data"]["resultType"] != "streams":
        raise ValueError("expected a Loki log stream response")
    streams = payload["data"]["result"]
    if sum(len(stream["values"]) for stream in streams) >= limit:
        if end - start <= 1:
            raise ValueError("Loki result exceeds the limit at one timestamp")
        middle = (start + end) // 2
        yield from loki_lines(args, selector, start, middle)
        yield from loki_lines(args, selector, middle, end)
        return
    for stream in streams:
        for _, line in stream["values"]:
            yield line


def event_sightings(lines, start, end):
    sightings = {}
    for line in lines:
        event = json.loads(line.split(MARKER, 1)[1])
        block = event["block_ns"]
        if start <= block < end:
            key = (event["hash"], block)
            seen = event["seen_ns"]
            previous = sightings.get(key, 0)
            sightings[key] = min(seen, previous) if seen and previous else seen or previous
    return sightings


def write_metrics(path, args, result, end):
    def label(value):
        return value.replace("\\", "\\\\").replace("\n", "\\n").replace('"', '\\"')

    labels = ",".join(
        f'{key}="{label(value)}"'
        for key, value in (("comparison_env", args.env), ("reference", args.reference),
                           ("candidate", args.candidate))
    )
    values = {**result, "window_end_timestamp_seconds": end / SECOND}
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as output:
            temporary = Path(output.name)
            for name, value in values.items():
                output.write(f"hl_mempool_compare_{name}{{{labels}}} {value}\n")
        temporary.chmod(0o644)
        temporary.replace(path)
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    modes = parser.add_subparsers(dest="mode", required=True)
    files = modes.add_parser("files", help="compare compact TSV exports from the nodes")
    files.add_argument("--start", type=timestamp_ns, required=True)
    files.add_argument("--end", type=timestamp_ns, required=True)
    for option in ("blocks", "reference-mempool", "candidate-mempool"):
        files.add_argument("--" + option, nargs="+", type=Path, required=True)
    loki = modes.add_parser("loki", help="publish a rolling comparison to node_exporter")
    for option in ("loki-url", "reference-selector", "candidate-selector", "reference",
                   "candidate", "env"):
        loki.add_argument("--" + option, required=True)
    loki.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()

    if args.mode == "files":
        start, end = args.start, args.end
        if start >= end:
            parser.error("--start must be before --end")
        committed = {}
        for hash_, block in tsv_records(args.blocks):
            if start <= block < end:
                committed[hash_] = min(committed.get(hash_, block), block)
        capture_start = start - 120 * SECOND
        capture_end = end + 30 * SECOND
        reference = file_sightings(args.reference_mempool, committed, capture_start, capture_end)
        candidate = file_sightings(args.candidate_mempool, committed, capture_start, capture_end)
        result = compare(reference, candidate)
    else:
        if args.reference == args.candidate or args.reference_selector == args.candidate_selector:
            parser.error("reference and candidate must identify different nodes")
        now = time.time_ns()
        end = now - 60 * SECOND
        start = end - 300 * SECOND
        reference = event_sightings(
            loki_lines(args, args.reference_selector, start - 30 * SECOND, now), start, end
        )
        candidate = event_sightings(
            loki_lines(args, args.candidate_selector, start - 30 * SECOND, now), start, end
        )
        result = compare(reference, candidate)
        write_metrics(args.output, args, result, end)

    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
