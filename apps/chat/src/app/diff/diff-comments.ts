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
      oldFile = line.slice(4).split('\t')[0].replace(/^a\//, '');
    } else if (line.startsWith('+++ ')) {
      newFile = line.slice(4).split('\t')[0].replace(/^b\//, '');
    }
    return { line, anchor };
  });
}
