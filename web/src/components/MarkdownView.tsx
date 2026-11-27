import React, { useMemo, useState } from "react";
import { marked, type Token, type Tokens } from "marked";
import { IconCheck, IconCopy } from "@tabler/icons-react";

interface MarkdownViewProps {
  text: string;
  onOpenLink?: (url: string) => void;
  onCopyText?: (text: string) => Promise<boolean> | void;
}

function isSafeURL(href: string): boolean {
  return /^https?:\/\//i.test(href.trim());
}

function CodeBlock({
  lang,
  text,
  onCopyText,
}: {
  lang?: string;
  text: string;
  onCopyText?: (text: string) => Promise<boolean> | void;
}) {
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      if (onCopyText) {
        const ok = await onCopyText(text);
        if (ok !== false) {
          setCopied(true);
          setTimeout(() => setCopied(false), 1600);
        }
        return;
      }
      await navigator.clipboard?.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 1600);
    } catch {
      // ignore
    }
  };

  return (
    <div className="md-code-block">
      <div className="md-code-head">
        <span>{lang || "code"}</span>
        <button type="button" className="md-copy-btn" onClick={handleCopy}>
          {copied ? <IconCheck size={14} stroke={1.8} /> : <IconCopy size={14} stroke={1.75} />}
          <span>{copied ? "已复制" : "复制"}</span>
        </button>
      </div>
      <pre className="md-pre">
        <code>{text}</code>
      </pre>
    </div>
  );
}

function renderInline(
  tokens: Token[] | undefined,
  onOpenLink?: (url: string) => void,
  keyPrefix = "i"
): React.ReactNode {
  if (!tokens || tokens.length === 0) return null;
  return tokens.map((tok, idx) => {
    const key = `${keyPrefix}-${idx}`;
    switch (tok.type) {
      case "text": {
        const t = tok as Tokens.Text;
        if (t.tokens && t.tokens.length > 0) {
          return <React.Fragment key={key}>{renderInline(t.tokens, onOpenLink, key)}</React.Fragment>;
        }
        return <React.Fragment key={key}>{t.text}</React.Fragment>;
      }
      case "strong":
        return <strong key={key}>{renderInline((tok as Tokens.Strong).tokens, onOpenLink, key)}</strong>;
      case "em":
        return <em key={key}>{renderInline((tok as Tokens.Em).tokens, onOpenLink, key)}</em>;
      case "del":
        return <del key={key}>{renderInline((tok as Tokens.Del).tokens, onOpenLink, key)}</del>;
      case "codespan":
        return (
          <code key={key} className="md-inline-code">
            {(tok as Tokens.Codespan).text}
          </code>
        );
      case "br":
        return <br key={key} />;
      case "escape":
        return <React.Fragment key={key}>{(tok as Tokens.Escape).text}</React.Fragment>;
      case "link": {
        const link = tok as Tokens.Link;
        const href = link.href || "";
        const label = link.tokens?.length ? renderInline(link.tokens, onOpenLink, key) : link.text || href;
        if (!isSafeURL(href)) {
          return <span key={key}>{label}</span>;
        }
        return (
          <a
            key={key}
            href={href}
            className="md-link"
            title={href}
            onClick={(e) => {
              e.preventDefault();
              onOpenLink?.(href);
            }}
          >
            {label}
          </a>
        );
      }
      case "image": {
        const img = tok as Tokens.Image;
        return (
          <span key={key} className="md-inline-code">
            [图片: {img.text || img.href}]
          </span>
        );
      }
      default:
        return <React.Fragment key={key}>{"raw" in tok ? String(tok.raw) : ""}</React.Fragment>;
    }
  });
}

function renderBlocks(
  tokens: Token[],
  onOpenLink?: (url: string) => void,
  onCopyText?: (text: string) => Promise<boolean> | void,
  keyPrefix = "b"
): React.ReactNode {
  return tokens.map((tok, idx) => {
    const key = `${keyPrefix}-${idx}`;
    switch (tok.type) {
      case "space":
        return null;
      case "heading": {
        const h = tok as Tokens.Heading;
        const Tag = `h${Math.min(Math.max(h.depth, 1), 4)}` as "h1" | "h2" | "h3" | "h4";
        return (
          <Tag key={key} className={`md-h md-h${h.depth}`}>
            {renderInline(h.tokens, onOpenLink, key)}
          </Tag>
        );
      }
      case "paragraph":
        return (
          <p key={key} className="md-p">
            {renderInline((tok as Tokens.Paragraph).tokens, onOpenLink, key)}
          </p>
        );
      case "text": {
        const t = tok as Tokens.Text;
        return (
          <p key={key} className="md-p">
            {t.tokens?.length ? renderInline(t.tokens, onOpenLink, key) : t.text}
          </p>
        );
      }
      case "code": {
        const c = tok as Tokens.Code;
        return <CodeBlock key={key} lang={c.lang} text={c.text} onCopyText={onCopyText} />;
      }
      case "blockquote":
        return (
          <blockquote key={key} className="md-quote">
            {renderBlocks((tok as Tokens.Blockquote).tokens, onOpenLink, onCopyText, key)}
          </blockquote>
        );
      case "hr":
        return <hr key={key} className="md-hr" />;
      case "list": {
        const list = tok as Tokens.List;
        const Tag = list.ordered ? "ol" : "ul";
        return (
          <Tag key={key} className="md-list" start={list.ordered && typeof list.start === "number" ? list.start : undefined}>
            {list.items.map((item, j) => (
              <li key={`${key}-${j}`} className="md-li">
                {item.task && (
                  <input
                    type="checkbox"
                    checked={Boolean(item.checked)}
                    readOnly
                    className="md-task-check"
                  />
                )}
                <div className="md-li-body">{renderBlocks(item.tokens, onOpenLink, onCopyText, `${key}-${j}`)}</div>
              </li>
            ))}
          </Tag>
        );
      }
      case "table": {
        const tbl = tok as Tokens.Table;
        return (
          <div key={key} className="md-table-wrap">
            <table className="md-table">
              <thead>
                <tr>
                  {tbl.header.map((cell, ci) => (
                    <th key={ci} style={{ textAlign: tbl.align[ci] || "left" }}>
                      {renderInline(cell.tokens, onOpenLink, `${key}-h-${ci}`)}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {tbl.rows.map((row, ri) => (
                  <tr key={ri}>
                    {row.map((cell, ci) => (
                      <td key={ci} style={{ textAlign: tbl.align[ci] || "left" }}>
                        {renderInline(cell.tokens, onOpenLink, `${key}-r-${ri}-${ci}`)}
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
      }
      case "html":
        return (
          <pre key={key} className="md-pre">
            <code>{(tok as Tokens.HTML).text}</code>
          </pre>
        );
      default:
        return (
          <p key={key} className="md-p">
            {"raw" in tok ? String(tok.raw) : ""}
          </p>
        );
    }
  });
}

export const MarkdownView = React.memo(function MarkdownView({ text, onOpenLink, onCopyText }: MarkdownViewProps) {
  const tokens = useMemo(() => {
    try {
      return marked.lexer(text || "", { gfm: true, breaks: true });
    } catch {
      return [];
    }
  }, [text]);

  if (!text) return null;
  return <div className="md-root">{renderBlocks(tokens, onOpenLink, onCopyText)}</div>;
});
