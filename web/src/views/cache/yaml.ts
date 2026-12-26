import type { SuggestedRuleResponse } from "../../types.generated";

const YAML_ESCAPES = new Map<number, string>([
  [0x00, "\\0"],
  [0x07, "\\a"],
  [0x08, "\\b"],
  [0x09, "\\t"],
  [0x0a, "\\n"],
  [0x0b, "\\v"],
  [0x0c, "\\f"],
  [0x0d, "\\r"],
  [0x1b, "\\e"],
  [0x22, '\\"'],
  [0x5c, "\\\\"],
  [0x85, "\\N"],
  [0xa0, "\\_"],
  [0x2028, "\\L"],
  [0x2029, "\\P"],
]);

export function yamlDoubleQuote(value: string): string {
  let out = '"';
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    const mapped = YAML_ESCAPES.get(code);
    if (mapped !== undefined) {
      out += mapped;
    } else if (code < 0x20 || (code >= 0x7f && code <= 0x9f)) {
      out += `\\x${code.toString(16).padStart(2, "0")}`;
    } else {
      out += value[i];
    }
  }
  return `${out}"`;
}

function sanitizeCommentText(value: string): string {
  let out = "";
  let inSpace = true;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    const isBreakOrControl =
      code < 0x20 ||
      (code >= 0x7f && code <= 0x9f) ||
      code === 0x0085 ||
      code === 0x2028 ||
      code === 0x2029 ||
      /\s/.test(value[i] ?? "");
    if (isBreakOrControl) {
      if (!inSpace) {
        out += " ";
        inSpace = true;
      }
    } else {
      out += value[i];
      inSpace = false;
    }
  }
  return out.trim();
}

function formatCommentExamples(examples: readonly string[]): string {
  const shown: string[] = [];
  for (const example of examples) {
    if (shown.length >= 3) {
      break;
    }
    const clean = sanitizeCommentText(example);
    if (clean) {
      shown.push(clean);
    }
  }
  return shown.join(", ");
}

export function formatSuggestedRulesYaml(suggestions: readonly SuggestedRuleResponse[]): string {
  if (suggestions.length === 0) {
    return "";
  }
  const lines = [
    "# Suggested rules from user/learned cache entries (copy into config.yaml):",
    "categorizer:",
    "  rules:",
  ];
  for (const rule of suggestions) {
    const sources = sanitizeCommentText(rule.sources.join(", "));
    const sourceSuffix = sources ? ` [${sources}]` : "";
    if (rule.contains) {
      const examples = formatCommentExamples(rule.examples);
      const exampleSuffix = examples ? ` (e.g., ${examples})` : "";
      lines.push(
        `    # ${rule.match_count} item(s), ${rule.total_hits} hit(s)${sourceSuffix}${exampleSuffix}`,
      );
      lines.push(`    - contains: ${yamlDoubleQuote(rule.contains)}`);
    } else {
      lines.push(`    # ${rule.total_hits} hit(s)${sourceSuffix}`);
      lines.push(`    - exact: ${yamlDoubleQuote(rule.exact ?? "")}`);
    }
    lines.push(`      category: ${yamlDoubleQuote(rule.category)}`);
  }
  return `${lines.join("\n")}\n`;
}
