const maxDiffLines = 60_000;
const maxLineDisplay = 2_000;

export function prefixBytes(before, after) {
  const limit = Math.min(before.length, after.length);
  let index = 0;
  while (index < limit && before[index] === after[index]) index++;
  return index;
}

// Format JSON for line comparison while preserving string escapes, duplicate keys,
// numbers and field order. The downloads retain all original bytes.
function replayLines(bytes) {
  const text = new TextDecoder().decode(bytes);
  try {
    JSON.parse(text);
  } catch {
    const lines = text.split('\n', maxDiffLines + 1);
    return lines.length <= maxDiffLines ? lines : null;
  }
  const lines = [];
  let depth = 0;
  let line = '';
  const indent = () => '  '.repeat(Math.min(depth, 24));
  const otherToken = /[^\s"{}\[\],:]+|[{}\[\],:]/y;
  for (let start = 0; start < text.length;) {
    if (text.charCodeAt(start) <= 32) {
      start++;
      continue;
    }
    if (lines.length >= maxDiffLines) return null;
    let end;
    if (text[start] === '"') {
      end = start + 1;
      while (text[end] !== '"') end += text[end] === '\\' ? 2 : 1;
      end++;
    } else {
      otherToken.lastIndex = start;
      otherToken.exec(text);
      end = otherToken.lastIndex;
    }
    const token = text.slice(start, end);
    start = end;
    if (token === '{' || token === '[') {
      line += token;
      lines.push(line);
      depth++;
      line = indent();
    } else if (token === '}' || token === ']') {
      if (line.trim()) lines.push(line);
      depth--;
      line = indent() + token;
    } else if (token === ',') {
      lines.push(line + token);
      line = indent();
    } else {
      line += token === ':' ? ': ' : token;
    }
  }
  if (line.trim()) lines.push(line);
  return lines;
}

export function replayDiff(before, after) {
  const oldLines = replayLines(before);
  const newLines = replayLines(after);
  if (!oldLines || !newLines) return { rows: [], limited: true };
  let start = 0;
  while (start < oldLines.length && start < newLines.length && oldLines[start] === newLines[start]) start++;
  let oldEnd = oldLines.length;
  let newEnd = newLines.length;
  while (oldEnd > start && newEnd > start && oldLines[oldEnd - 1] === newLines[newEnd - 1]) {
    oldEnd--;
    newEnd--;
  }
  const width = newEnd - start + 1;
  const cells = (oldEnd - start + 1) * width;
  const coarse = oldEnd > start && newEnd > start && cells > 1_000_000;
  const rows = [];
  let limited = false;
  const add = (mark, lines, index) => {
    const text = lines[index];
    const shown = text.length <= maxLineDisplay ? text : text.slice(0, maxLineDisplay) + '…';
    limited ||= shown !== text;
    rows.push(`${mark} ${index + 1}  ${shown}`);
  };
  let i = oldEnd;
  let j = start;
  if (!coarse && oldEnd > start && newEnd > start) {
    const lengths = new Uint32Array(cells);
    const cell = (i, j) => (i - start) * width + j - start;
    for (i = oldEnd - 1; i >= start; i--) {
      for (j = newEnd - 1; j >= start; j--) {
        lengths[cell(i, j)] = oldLines[i] === newLines[j] ? 1 + lengths[cell(i + 1, j + 1)] :
          Math.max(lengths[cell(i + 1, j)], lengths[cell(i, j + 1)]);
      }
    }
    i = j = start;
    while (i < oldEnd && j < newEnd) {
      if (oldLines[i] === newLines[j]) {
        i++;
        j++;
      } else if (lengths[cell(i + 1, j)] >= lengths[cell(i, j + 1)]) {
        add('−', oldLines, i++);
      } else {
        add('+', newLines, j++);
      }
    }
  } else {
    i = start;
  }
  while (i < oldEnd) add('−', oldLines, i++);
  while (j < newEnd) add('+', newLines, j++);
  return { rows, coarse, limited };
}
