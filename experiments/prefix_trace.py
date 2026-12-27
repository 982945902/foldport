"""Join local Foldport prefix deltas to Magpie usage without copying prompts."""
import argparse
import hashlib
import json
from collections import Counter
from datetime import datetime, timedelta
from pathlib import Path


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()[:32]


def samples(log, usage, session, *, timing=False):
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
            if timing:
                route = [row.get(k) for k in ('provider', 'providerAccount', 'model', 'effort', 'req', 'ws')]
                if all(route[:3]) and row.get('t') and isinstance(row.get('ms'), (int, float)) and row['ms'] >= 0:
                    event['route'] = tuple(route)
                    event['end'] = datetime.fromisoformat(row['t'].replace('Z', '+00:00')) + timedelta(milliseconds=row['ms'])
        yield event


def idle_report(events):
    """Effective reuse on a stable route, not a provider TTL estimate."""
    previous = None
    counts = Counter()
    groups = {}
    for event in events:
        prior, previous = previous, event
        if not prior or event.get('previous') != prior['request'] or event.get('branch_changed'):
            counts['boundary'] += 1
            continue
        if not event.get('route') or not prior.get('route') or prior['route'] != event['route']:
            counts['unmatched_or_route_change'] += 1
            continue
        if prior['input'] <= 0 or prior['cached'] < .9 * prior['input']:
            counts['not_warm'] += 1
            continue
        gap = (datetime.fromisoformat(event['at'].replace('Z', '+00:00')) - prior['end']).total_seconds()
        if gap < 0:
            counts['overlap'] += 1
            continue
        delta = event.get('egress', {})
        change = delta.get('change')
        if not change or change == 'limit' or delta.get('controls'):
            counts['unknown_or_controls'] += 1
            continue
        interval = next((label for limit, label in [(60, '<1m'), (300, '1-5m'), (900, '5-15m'), (1800, '15-30m'), (3600, '30-60m')] if gap < limit), '>=60m')
        kind = change if change in ('same', 'append') else 'rewrite'
        stats = groups.setdefault((interval, kind), Counter())
        stats['pairs'] += 1
        stats['zero_hits'] += int(event['cached'] == 0)
        stats['baseline'] += prior['cached']
        stats['retained'] += min(prior['cached'], event['cached'])
    return {'excluded': counts, 'groups': [dict(interval=i, kind=k, pairs=s['pairs'], zero_hits=s['zero_hits'],
            retained_share=round(s['retained'] / s['baseline'], 5)) for (i, k), s in groups.items()]}


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('log', type=Path)
    parser.add_argument('session')
    parser.add_argument('--usage', type=Path, default=Path.home() / '.config/magpie/usage.jsonl')
    parser.add_argument('--idle', action='store_true', help='Aggregate idle gaps for matched warm pairs without exposing route identities')
    args = parser.parse_args()
    events = samples(args.log, args.usage, args.session, timing=args.idle)
    if args.idle:
        print(json.dumps(idle_report(events), separators=(',', ':')))
    else:
        for sample in events:
            print(json.dumps(sample, separators=(',', ':')))
