export interface LineAnchor {
  path: string;
  number: number;
  side: 'old' | 'new';
}

export interface DiffComment extends LineAnchor {
  key: string;
  repository: string;
  text: string;
}

// Git quotes names containing control characters or (by default) UTF-8
// bytes. Decode contiguous octal runs as bytes before stripping a/ or b/.
function headerPath(header: string, side: 'a' | 'b'): string {
  let name = header.slice(4).split('\t')[0];
  if (name.startsWith('"') && name.endsWith('"')) {
    const escapes: Record<string, string> = {
      a: '\u0007',
      b: '\b',
      t: '\t',
      n: '\n',
      v: '\v',
      f: '\f',
      r: '\r',
      '"': '"',
      '\\': '\\',
    };
    name = name
      .slice(1, -1)
      .replace(/(?:\\[0-3][0-7]{2})+|\\(.)/g, (raw, escape?: string) => {
        if (escape !== undefined) return escapes[escape] ?? raw;
        const bytes = raw
          .split('\\')
          .slice(1)
          .map((part: string) => parseInt(part, 8));
        return new TextDecoder().decode(Uint8Array.from(bytes));
      });
  }
  return name.startsWith(`${side}/`) ? name.slice(2) : name;
}

// File headers can look like added or deleted code. Interpret them only
// outside a hunk, and count each side independently across context lines.
export function diffLines(diff: string) {
  let oldFile = '',
    newFile = '';
  let oldLine = 0,
    newLine = 0;
  let oldLeft = 0,
    newLeft = 0;
  return diff.split('\n').map((line) => {
    let anchor: LineAnchor | undefined;
    const hunk = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@/.exec(line);
    if (line.startsWith('diff ')) {
      oldFile = newFile = '';
      oldLeft = newLeft = 0;
    } else if (hunk) {
      oldLine = Number(hunk[1]);
      newLine = Number(hunk[3]);
      oldLeft = Number(hunk[2] ?? 1);
      newLeft = Number(hunk[4] ?? 1);
    } else if ((oldLeft || newLeft) && /^[ +-]/.test(line)) {
      const removed = line[0] === '-';
      const path = removed ? oldFile : newFile;
      const number = removed ? oldLine : newLine;
      if (path && path !== '/dev/null' && number > 0) {
        anchor = { path, number, side: removed ? 'old' : 'new' };
      }
      if (!removed && newLeft) {
        newLine++;
        newLeft--;
      }
      if (line[0] !== '+' && oldLeft) {
        oldLine++;
        oldLeft--;
      }
    } else if (line.startsWith('--- ')) {
      oldFile = headerPath(line, 'a');
    } else if (line.startsWith('+++ ')) {
      newFile = headerPath(line, 'b');
    }
    return { line, anchor };
  });
}
