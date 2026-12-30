import { createHmac } from 'node:crypto';

// irta（社内プレプリントサーバー）へ「この人は今このアプリにログインしている」と伝える署名を作る。
// 検証する側は irta の internal/auth/sso.go。形式を変えるときは両方を同時に直す。

export type IrtaPerson = { id: string; name: string; email: string };

const LIFETIME_SEC = 60;

/** irta が作る使い捨ての値。英大文字と数字だけの短い文字列で、それ以外は受け付けない。 */
export const isIrtaNonce = (v: string | null): v is string => typeof v === 'string' && /^[A-Z0-9]{8,64}$/.test(v);

export function signIrtaAssertion(secret: string, irtaUrl: string, nonce: string, person: IrtaPerson, nowMs = Date.now()): string {
  if (secret.length < 32) throw new Error('IRTA_SSO_SECRET must be at least 32 characters');
  const iat = Math.floor(nowMs / 1000);
  const payload = Buffer.from(JSON.stringify({
    iss: 'shared-webmail-app',
    aud: irtaUrl,
    nonce,
    sub: person.id,
    name: person.name,
    email: person.email,
    iat,
    exp: iat + LIFETIME_SEC,
  })).toString('base64url');
  const mac = createHmac('sha256', secret).update(`irta-sso-v1.${payload}`).digest('base64url');
  return `${payload}.${mac}`;
}
