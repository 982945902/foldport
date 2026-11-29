#!/usr/bin/env python3
"""Foldport v1 stdio plugin. Equal scores preserve the upstream search order."""
import json
import sys

settings = {}


def rerank(args, inputs):
    hits = list(args.get('hits', []))
    for key in sorted(inputs):
        batch = inputs[key]
        if isinstance(batch, dict):
            hits.extend(batch.get('hits') or [])
    terms = set(args.get('prefer', settings.get('prefer', '')).casefold().split())
    limit = args.get('limit', 10)
    if not isinstance(limit, int) or not 1 <= limit <= 100:
        raise ValueError('limit must be an integer between 1 and 100')
    ranked = []
    for hit in hits:
        ref, text = hit['ref'], hit['snippet'].casefold()
        if not isinstance(ref, str) or not ref:
            raise ValueError('each hit requires a text reference')
        score = sum(term in text for term in terms)
        ranked.append((score, ref))
    ranked.sort(key=lambda pair: -pair[0])
    return {'refs': list(dict.fromkeys(ref for _, ref in ranked))[:limit]}


def dispatch(method, params):
    if method == 'initialize':
        if params['api'] != 1 or params['id'] != 'rerank':
            raise ValueError('incompatible plugin or API')
        return {'api': 1, 'id': 'rerank'}
    if method == 'activate':
        settings.update(params)
        return None
    if method == 'dispose':
        return None
    if method == 'invoke' and params['kernel'] == 'rerank.prefer':
        return rerank(params.get('args') or {}, params.get('inputs') or {})
    raise ValueError('unknown plugin method or kernel')


for line in sys.stdin:
    message = json.loads(line)
    if 'id' not in message:
        continue
    reply = {'jsonrpc': '2.0', 'id': message['id']}
    try:
        reply['result'] = dispatch(message['method'], message.get('params') or {})
    except (KeyError, TypeError, ValueError, AttributeError) as error:
        reply['error'] = {'code': -32602, 'message': str(error)}
    print(json.dumps(reply, ensure_ascii=False), flush=True)
    if message['method'] == 'dispose':
        break
