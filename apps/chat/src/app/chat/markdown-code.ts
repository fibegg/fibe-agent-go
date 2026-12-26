interface MarkdownPart {
  text: string;
  code: boolean;
}

// Chat interprets mentions and mode announcements before rendering Markdown.
// Preserve offsets and the exact bytes of code, even in an unfinished fence.
export class MarkdownCode {
  private fence = '';

  line(line: string): MarkdownPart[] {
    const literal = [{ text: line, code: true }];
    const opening = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(line);
    if (this.fence) {
      if (opening && opening[1].startsWith(this.fence) && !opening[2].trim()) {
        this.fence = '';
      }
      return literal;
    }
    if (opening && !(opening[1][0] === '`' && opening[2].includes('`'))) {
      this.fence = opening[1];
      return literal;
    }
    if (/^(?: {4}| {0,3}\t)/.test(line)) return literal;
    if (!line.includes('`')) return [{ text: line, code: false }];

    // Inline code closes with exactly the same number of backticks. Index
    // the last such run so unmatched delimiters cannot cause repeated scans.
    const ticks = Array.from(line.matchAll(/`+/g));
    const last = new Map(ticks.map((tick, index) => [tick[0].length, index]));
    const out: MarkdownPart[] = [];
    let offset = 0;
    for (let i = 0; i < ticks.length; i++) {
      const start = ticks[i].index;
      const length = ticks[i][0].length;
      if (last.get(length) === i) continue;
      let slashes = 0;
      while (line[start - slashes - 1] === '\\') slashes++;
      if (slashes % 2 !== 0) continue;
      if (start > offset)
        out.push({ text: line.slice(offset, start), code: false });
      do {
        i++;
      } while (ticks[i][0].length !== length);
      offset = ticks[i].index + length;
      out.push({ text: line.slice(start, offset), code: true });
    }
    if (offset < line.length)
      out.push({ text: line.slice(offset), code: false });
    return out;
  }
}
