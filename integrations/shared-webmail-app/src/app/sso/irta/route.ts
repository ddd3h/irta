import { NextRequest, NextResponse } from 'next/server';
import { getSession } from '@/lib/auth';
import { logAudit } from '@/lib/audit';
import { prisma } from '@/lib/db';
import { isIrtaNonce, signIrtaAssertion } from '@/lib/irta-sso';

export const dynamic = 'force-dynamic';

const text = (body: string, status: number) =>
  new NextResponse(body, { status, headers: { 'Content-Type': 'text/plain; charset=utf-8', 'Cache-Control': 'no-store' } });

/** GET /sso/irta?nonce=... : irta（社内プレプリントサーバー）へのログイン。
 *  ここへ来る前に src/proxy.ts が、ログイン・2段階認証・接続元の確認を済ませている。
 *  戻り先は環境変数の IRTA_URL だけで、リクエストからは決められない（別サイトへ飛ばされない）。 */
export async function GET(req: NextRequest) {
  const url = process.env.IRTA_URL?.replace(/\/+$/, '');
  const secret = process.env.IRTA_SSO_SECRET;
  if (!url || !secret) return text('irtaとの連携は設定されていません。', 404);

  // ログイン直後の画面遷移は、まず fetch でこのページを読みに来る。そこでは署名を渡さず、
  // ふつうのページ移動としてやり直させる（text/plain を受け取ると Next.js はそうする）。
  if (req.headers.get('sec-fetch-mode') !== 'navigate') return text('irtaを開いています。', 200);

  const nonce = req.nextUrl.searchParams.get('nonce');
  if (!isIrtaNonce(nonce)) return text('irtaのログイン画面からやり直してください。', 400);

  const session = await getSession();
  if (!session) return NextResponse.redirect(new URL('/login', process.env.NEXT_PUBLIC_APP_URL || req.url));
  const user = await prisma.users.findUnique({ where: { id: session.userId }, select: { id: true, name: true, email: true, locked_at: true } });
  if (!user || user.locked_at) return text('このアカウントでは利用できません。', 403);

  await logAudit({ actorUserId: user.id, actionType: 'irta_login', targetType: 'user', targetId: user.id });
  const target = new URL('/auth/webmail/callback', url);
  target.searchParams.set('token', signIrtaAssertion(secret, url, nonce, user));
  const res = NextResponse.redirect(target, 303);
  res.headers.set('Cache-Control', 'no-store');
  res.headers.set('Referrer-Policy', 'no-referrer');
  return res;
}
