// 実行: node --test integrations/shared-webmail-app/irta-sso.test.mjs
// ここで確かめる値は、irta側の internal/auth/vector_test.go と同じもの。
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { isIrtaNonce, signIrtaAssertion } from './src/lib/irta-sso.ts';

const person = { id: 'user_1', name: '山田 太郎', email: 'taro@example.com' };
const sign = () => signIrtaAssertion('test-secret-test-secret-test-secret', 'https://irta.example.com', 'NONCE234', person, 1_800_000_000_000);

test('irta側が検証する値と一致する', () => {
  const go = readFileSync(new URL('../../internal/auth/vector_test.go', import.meta.url), 'utf8');
  assert.ok(go.includes(sign()), `vector_test.go の値を更新してください: ${sign()}`);
});

test('短い鍵を拒否する', () => {
  assert.throws(() => signIrtaAssertion('short', 'https://irta.example.com', 'NONCE234', person));
});

test('nonceの形を確かめる', () => {
  assert.ok(isIrtaNonce('ABCDEFGH23456789ABCDEFGH23'));
  for (const bad of [null, '', 'short', 'lowercase1', 'A'.repeat(65), 'ABCDEFGH&x=1']) assert.equal(isIrtaNonce(bad), false);
});
