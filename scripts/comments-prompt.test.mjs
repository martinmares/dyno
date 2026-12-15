import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import vm from 'node:vm';

const source = readFileSync(new URL('../assets/app.js', import.meta.url), 'utf8');
const helpers = source.slice(source.indexOf('function formatCommentsPrompt('), source.indexOf('function appendSavedComment('));

test('exports the live document notes, source location and replies as an AI prompt', async () => {
  const top = { closest: () => null };
  const first = {
    dataset: { commentAnchor: 'monitoring', commentQuote: 'es-copy-indices\nnext line', commentBody: 'Add a **sample**.\n\nExplain placement.' },
    parentElement: top,
  };
  const reply = { dataset: { commentBody: 'Use the latest version.' }, parentElement: { closest: () => first } };
  const note = { dataset: { commentBody: 'Improve the introduction.' }, parentElement: top };
  const resolved = { dataset: { commentResolved: '', commentBody: 'Already done.' }, parentElement: top };
  const status = { hidden: true };
  let copied;
  const context = vm.createContext({
    URL,
    window: { location: { href: 'http://localhost:3000/docs/example?comment_context=one#monitoring' } },
    document: { getElementById: () => ({ closest: () => ({ textContent: 'Monitoring' }) }) },
    navigator: { clipboard: { async writeText(value) { copied = value; } } },
  });
  vm.runInContext(helpers, context);
  const root = {
    dataset: { commentsTitle: 'Example', commentsSource: 'Design/Example.md' },
    querySelector: () => status,
    querySelectorAll: () => [first, resolved, reply, note],
  };
  await context.copyCommentsPrompt(root);
  assert.match(copied, /Source file \(relative to documentation root\): Design\/Example\.md/);
  assert.match(copied, /Page URL: http:\/\/localhost:3000\/docs\/example\n/);
  assert.match(copied, /Section: Monitoring \(#monitoring\)/);
  assert.match(copied, /> es-copy-indices\n> next line/);
  assert.match(copied, /> Add a \*\*sample\*\*\.\n> \n> Explain placement\./);
  assert.match(copied, /Comment 2 \(reply to 1\)\nSection: Monitoring/);
  assert.match(copied, /Comment 3\nLocation: whole document; no passage saved\./);
  assert.doesNotMatch(copied, /Already done/);
  assert.equal(status.textContent, 'AI prompt copied to clipboard.');
  root.querySelectorAll = () => [resolved];
  await context.copyCommentsPrompt(root);
  assert.equal(status.textContent, 'No open comments to copy.');
});
