import { readFileSync } from 'node:fs';
import path from 'node:path';
import { describe, expect, it } from 'vitest';

const THEME_CSS_PATH = path.resolve(__dirname, '../src/styles/theme.css');
const COMPOSER_TSX_PATH = path.resolve(__dirname, '../src/components/ComposerBar.tsx');
const THEME_CSS = readFileSync(THEME_CSS_PATH, 'utf-8');
const COMPOSER_TSX = readFileSync(COMPOSER_TSX_PATH, 'utf-8');

function extractRuleBlock(css: string, selectorRegex: RegExp): string {
  const match = css.match(selectorRegex);
  expect(match, `Expected CSS rule matching ${selectorRegex}`).not.toBeNull();
  return match![0];
}

describe('Crisp IDE design tokens & radius consistency (#162 B)', () => {
  it('defines the unified crisp IDE radius scale in :root and tight shadows in dark & light themes', () => {
    const rootBlock = extractRuleBlock(THEME_CSS, /:root\s*\{[^}]*\}/s);
    expect(rootBlock).toContain('--radius-xs: 2px;');
    expect(rootBlock).toContain('--radius-sm: 4px;');
    expect(rootBlock).toContain('--radius-md: 5px;');
    expect(rootBlock).toContain('--radius-lg: 6px;');

    const darkBlock = extractRuleBlock(THEME_CSS, /:root,\s*\[data-theme='dark'\]\s*\{[^}]*\}/s);
    expect(darkBlock).toContain('--border-subtle:');
    expect(darkBlock).toContain('--border-strong:');
    expect(darkBlock).toContain('--shadow-popover:');

    const lightBlock = extractRuleBlock(THEME_CSS, /\[data-theme='light'\]\s*\{[^}]*\}/s);
    expect(lightBlock).toContain('--border-subtle:');
    expect(lightBlock).toContain('--border-strong:');
    expect(lightBlock).toContain('--shadow-popover:');
  });

  it('tightens chat bubbles, composer container, modals, and popovers to var(--radius-lg) (6px)', () => {
    const lgSelectors: RegExp[] = [
      /^\.turn-card\s*\{[^}]*\}/ms,
      /^\.turn-card\.user\s*\{[^}]*\}/ms,
      /^\.turn-card\.assistant\s*\{[^}]*\}/ms,
      /^\.turn-card\.system\s*\{[^}]*\}/ms,
      /^\.composer-capsule\s*\{[^}]*\}/ms,
      /^\.composer-capsule\.has-reply-target\s*\{[^}]*\}/ms,
      /^\.composer-slash-popover\s*\{[^}]*\}/ms,
      /^\.modal-card\s*\{[^}]*\}/ms,
      /^\.statusbar-quota-popover\s*\{[^}]*\}/ms,
      /^\.context-usage-popover\s*\{[^}]*\}/ms,
      /^\.selection-popover\s*\{[^}]*\}/ms,
      /^\.chrome-more-popover\s*\{[^}]*\}/ms,
      /^\.plugin-widget-popover\s*\{[^}]*\}/ms,
      /^\.bootstrap-card\s*\{[^}]*\}/ms,
    ];

    for (const selector of lgSelectors) {
      const block = extractRuleBlock(THEME_CSS, selector);
      expect(block).toMatch(/border-radius:\s*var\(--radius-lg\);/);
    }
  });

  it('applies var(--radius-md) (5px) to cards & panels and var(--radius-sm) (4px) to status badges & chips', () => {
    const mdSelectors: RegExp[] = [
      /^\.tool-group\s*\{[^}]*\}/ms,
      /^\.local-context-card\s*\{[^}]*\}/ms,
      /^\.secretary-hero-card\s*\{[^}]*\}/ms,
      /^\.decision-card\s*\{[^}]*\}/ms,
      /^\.inspector-section\s*\{[^}]*\}/ms,
      /^\.plugin-widget-item\s*\{[^}]*\}/ms,
    ];

    for (const selector of mdSelectors) {
      const block = extractRuleBlock(THEME_CSS, selector);
      expect(block).toMatch(/border-radius:\s*var\(--radius-md\);/);
    }

    const smSelectors: RegExp[] = [
      /^\.topbar-metric-pill\s*\{[^}]*\}/ms,
      /^\.tui-capsule\s*\{[^}]*\}/ms,
      /^\.statusbar-pill\s*\{[^}]*\}/ms,
      /^\.statusbar-remote-badge\s*\{[^}]*\}/ms,
      /^\.plugin-widget-badge\s*\{[^}]*\}/ms,
      /^\.composer-send-btn\s*\{[^}]*\}/ms,
    ];

    for (const selector of smSelectors) {
      const block = extractRuleBlock(THEME_CSS, selector);
      expect(block).toMatch(/border-radius:\s*var\(--radius-sm\);/);
    }
  });

  it('forbids consumer-grade large border-radius (>= 10px or pill 99px/999px) across theme.css and ComposerBar', () => {
    const forbiddenMatches: string[] = [];
    const lines = THEME_CSS.split('\n');
    for (let i = 0; i < lines.length; i += 1) {
      const line = lines[i];
      if (!/border-(?:[a-z-]+-)?radius\s*:/.test(line)) continue;
      // Extract all px numeric values on this border-radius declaration
      const pxValues = [...line.matchAll(/(\d+(?:\.\d+)?)px/g)].map((m) => Number(m[1]));
      if (pxValues.some((v) => v >= 10)) {
        forbiddenMatches.push(`L${i + 1}: ${line.trim()}`);
      }
    }

    expect(forbiddenMatches).toEqual([]);
    // ComposerBar inline conflict banner must not hardcode large numeric borderRadius
    expect(COMPOSER_TSX).not.toMatch(/borderRadius:\s*(?:1\d|[2-9]\d|\d{3,})\b/);
  });
});
