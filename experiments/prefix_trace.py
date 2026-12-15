"""Join local Foldport prefix deltas to Magpie usage without copying prompts."""
import argparse
import hashlib
import json
from pathlib import Path


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()[:32]


def samples(log, usage, session):
    events = []
    with log.open('rb') as lines:
        for line in lines:
            _, marker, body = line.partition(b'foldport prefix_trace ')
            if marker and body.endswith(b'\n'):
                event = json.loads(body)
                if event['session_hash'] == digest(session):
                    events.append(event)
    wanted = {e['response_hash'] for e in events if e['response_hash']}
    matches = {}
    if wanted:
        needle = session.encode()
        with usage.open('rb') as lines:
            for line in lines:
                if needle not in line or not line.endswith(b'\n'):
                    continue
                row = json.loads(line)
                if row.get('session') != session or not row.get('response_id') or row.get('status') != 200:
                    continue
                key = digest(row['response_id'])
                if key in wanted:
                    matches[key] = None if key in matches else row
    for event in events:
        key = event['response_hash']
        row = matches.get(key)
        if not row:
            event['join'] = 'ambiguous' if key in matches else 'missing'
        elif (row.get('in') is None or row.get('cache_read') != event['cached'] or
              event['cached'] is None or row['in'] + row['cache_read'] != event['input']):
            event['join'] = 'usage_mismatch'
        else:
            up, plain = row.get('up_bytes') or 0, row.get('plain_bytes') or 0
            transport = 'unknown'
            if up > 0 and plain > 0 and row.get('ws') is not None:
                transport = 'incremental' if row['ws'] and up * 2 < plain else 'full'
            event.update(join='matched', up_bytes=up, plain_bytes=plain, transport=transport,
                         uncached=row['in'])
        yield event


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('log', type=Path)
    parser.add_argument('session')
    parser.add_argument('--usage', type=Path, default=Path.home() / '.config/magpie/usage.jsonl')
    args = parser.parse_args()
    for sample in samples(args.log, args.usage, args.session):
        print(json.dumps(sample, separators=(',', ':')))
