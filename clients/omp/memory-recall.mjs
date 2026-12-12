// Model scores select journal records by position. Keys, citations and the
// actual text returned to the caller always come from the current branch.
export const unsafe = /[\x00-\x1f<>]|```|:\/\/|bearer|password|passwd|secret|credentials?|api[_ -]?key|(?:access[_ -]?|refresh[_ -]?)?token\s*(?:[:=]|is\b)|authorization|cookie|private key|密码|密钥|令牌|凭证|[a-z0-9_+/=-]{36,}|(?:^|\s)(?:sudo|curl|ssh|export|rm|git|npm|go test)\s/i;
const poolSize = 12;
const common = /^(?:and|the|for|was|were|that|this|with|when|what|why|how|did|does|our|from|can|you|before|which|about|之前|当时|当初|什么|怎么|我们|那个|这个|为什|么会|一下|哪个|现在|还是|方案)$/;
const rejected = /放弃|没(?:有)?(?:选|用|采用)|否决|排除|弃用|淘汰|哪[种个项].{0,12}(?:不能|无法|没能)|\b(?:drop(?:ped)?|ruled? out|abandon(?:ed)?|reject(?:ed)?|discard(?:ed)?)\b/i;
const limit = /上限|限额|最大|最多|\b(?:max(?:imum)?|limit|cap)\b/i;
const historical = /当初|上次|当时|之前|历史|后来|曾经|最后|哪[种个项]|为何|为什么|\b(?:previously|earlier|decided|which|why|prior|remember)\b/i;

function terms(text) {
  const result = new Set();
  for (const [word] of text.toLowerCase().matchAll(/[\p{Script=Han}]+|[a-z0-9]+/gu)) {
    if (/^[a-z0-9_]/.test(word)) {
      if (word.length >= 3 && !common.test(word)) result.add(word);
    } else {
      for (let i = 1; i < word.length; i++) {
        const pair = word.slice(i - 1, i + 1);
        if (!common.test(pair)) result.add(pair);
      }
    }
  }
  return result;
}

export function promptText(user) {
  if (typeof user.content === 'string') return user.content.slice(0, 2048).trim();
  let text = '';
  for (const part of user.content) {
    if (part.type === 'text') text += ' ' + part.text.slice(0, 2048 - text.length);
    if (text.length >= 2048) break;
  }
  return text.trim();
}

// Only a request for supporting material can trigger an archive read. Merely
// discussing a test, asking why, or continuing a task should not fetch logs.
export function asksForEvidence(text) {
  if (text.length > 512 || unsafe.test(text) || /(?:别|无需|不要|不用|不必|不需要).{0,10}(?:依据|证据|日志|原文|出处|测试|引用)|\b(?:without|no need|do not|don't)\b/i.test(text)) return false;
  return /(?:证据|出处|原文|原话|凭什么|有何依据|什么依据|依据[呢是在哪？?]|哪.{0,6}(?:测试|用例|日志|实验|记录|证明)|(?:给|看|贴|找|出示|引用).{0,8}(?:日志|依据|测试结果|记录))|\b(?:evidence|proof|citations?|cite|which (?:test|run|log|experiment)|(?:show|quote|provide|find)\b.{0,28}\b(?:logs?|results?|source|original|receipts?))\b/i.test(text);
}

export function evidenceTerms(text) {
  const words = [...terms(text)].filter(w => w.length <= 64 && !/^(?:test|tests|decision|result|results|error|failed|pass|passed|测试|结果|失败|通过|决定|结论)$/.test(w));
  // Preserve named identifiers even at the end of a long Chinese sentence.
  words.sort((a, b) => Number(/^[a-z0-9]/.test(b)) - Number(/^[a-z0-9]/.test(a)));
  return words.slice(0, 12);
}

export async function searchNotes(notes, query, owner, score, { signal, explicit = false, previous } = {}) {
  const tokens = new Set(query.match(/[\w.-]+/g));
  for (const word of tokens) if (word.endsWith('.')) tokens.add(word.slice(0, -1));
  const active = notes.filter(n => n.kind !== 'consumed').reverse();
  const direct = active.filter(n => tokens.has(n.key) || tokens.has(n.evidence) ||
    n.corroboratedBy?.startsWith('fp_') && tokens.has(n.corroboratedBy));
  if (direct.length) return direct.slice(0, 6);
  // A named symbol is stronger evidence than a matching category. Never
  // answer a question about a different symbol just because it was rejected.
  const symbols = new Set();
  const mixed = /\p{Script=Han}/u.test(query);
  for (const match of query.matchAll(/[A-Za-z][\w.-]*/g)) {
    const word = match[0];
    if (mixed || word.includes('_') || /[A-Z]/.test(word.slice(match.index ? 0 : 1))) {
      symbols.add(word.replace(/\.$/, '').toLowerCase());
    }
  }
  let scope = active;
  if (symbols.size) {
    scope = active.filter(note => {
      for (const [word] of note.text.toLowerCase().matchAll(/[a-z][\w.-]*/g)) {
        if (symbols.has(word.replace(/\.$/, ''))) return true;
      }
      return false;
    });
    if (scope.length < 2) return scope;
  }

  // The ranker's absolute scores can vary with passage length. Restrict
  // competition to matching subjects or the requested kind of decision.
  const lookFor = terms(query);
  const whyRejected = rejected.test(query);
  const asksLimit = limit.test(query);
  const candidates = [];
  for (const note of scope) {
    const words = terms(note.text);
    let weight = 0;
    for (const term of lookFor) if (words.has(term)) weight += /^[a-z0-9]/.test(term) ? 2 : 1;
    const typed = whyRejected && note.kind === 'rejected' || asksLimit && note.kind === 'decision' &&
      (limit.test(note.text) || words.has('limit') || words.has('max'));
    if (typed || weight || symbols.size) candidates.push({ note, typed, weight });
  }
  const typed = candidates.filter(c => c.typed);
  if (previous && !symbols.size && !typed.length && !candidates.some(c => c.weight >= 2) &&
      /它|那|这|当时|刚才|上述|哪[次条个一]|^(?:请|给我|看|贴|有|能否|能不能|出示|提供|具体|拿出|找|下|什么){0,4}(?:证据|出处|原文|依据)|\b(?:that|this|it|those|which|show|cite|proof|evidence)\b/i.test(query)) {
    const focus = await previous();
    if (focus?.length) return focus;
  }
  if (typed.length === 1 && !candidates.some(c => !c.typed && c.weight >= 2)) return [typed[0].note];
  candidates.sort((a, b) => b.weight - a.weight || Number(b.typed) - Number(a.typed));

  // With no lexical anchor, only an explicitly historical question can
  // promote a decision on meaning alone. Do not fill the pool with receipts.
  const semantic = !candidates.length;
  if (semantic && !explicit && !historical.test(query)) return [];
  const matches = semantic ? scope.filter(n => n.kind === 'decision' || n.kind === 'rejected') : candidates.map(c => c.note);
  if (score && query.length <= 512 && !unsafe.test(query)) {
    const pool = matches.filter(n => !unsafe.test(n.text)).slice(0, poolSize);
    if (pool.length) {
      const scores = await score(owner, query, pool.map(n => `${n.kind}: ${n.text}`), signal);
      if (Array.isArray(scores) && scores.length === pool.length && scores.every(s => Number.isFinite(s) && s >= 0 && s <= 1)) {
        const ranked = pool.map((note, i) => ({ note, score: scores[i] })).sort((a, b) => b.score - a.score);
        if (semantic) {
          const [best, next] = ranked;
          return best.score >= 0.85 && (!next || best.score - next.score >= 0.2) ? [best.note] : [];
        }
        return ranked.filter(c => symbols.size || c.score >= 0.7).slice(0, 3).map(c => c.note);
      }
    }
  }
  return candidates.filter(c => symbols.size || c.typed || c.weight >= 2).slice(0, 3).map(c => c.note);
}
