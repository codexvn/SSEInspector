import { LessThanOrEqual } from 'typeorm';
import { AppDataSource } from '../db';
import { WebAuthMetadata } from '../entity/WebAuthMetadata';
import { WebAuthSession } from '../entity/WebAuthSession';

/** 密码变化或关闭认证时原子撤销所有管理会话，避免旧密码恢复后重用会话。 */
export async function configureWebAuth(fingerprint: string | null): Promise<void> {
  await AppDataSource.transaction(async manager => {
    const metadata = manager.getRepository(WebAuthMetadata);
    const sessions = manager.getRepository(WebAuthSession);
    const current = await metadata.findOneBy({ id: 'password' });
    if (fingerprint === null || current?.password_fingerprint !== fingerprint) {
      await sessions.createQueryBuilder().delete().execute();
    }
    if (fingerprint === null) await metadata.delete({ id: 'password' });
    else await metadata.save({ id: 'password', password_fingerprint: fingerprint });
  });
}

/** 只返回未过期会话，失效状态不因数据库清理延迟而扩大访问权限。 */
export async function getWebSession(id: string): Promise<string | null> {
  const row = await AppDataSource.getRepository(WebAuthSession).findOneBy({ id_hash: id });
  return row && row.expires_at > Date.now() ? row.data : null;
}

export async function setWebSession(id: string, data: string, expires: number): Promise<void> {
  await AppDataSource.transaction(async manager => {
    const sessions = manager.getRepository(WebAuthSession);
    await sessions.delete({ expires_at: LessThanOrEqual(Date.now()) });
    if (!await sessions.existsBy({ id_hash: id }) && await sessions.count() >= 1000) {
      throw new Error('管理会话已达上限');
    }
    await sessions.save({ id_hash: id, data, expires_at: expires });
  });
}

/** 空闲过期时间至多每分钟更新一次，避免每个管理请求触发写入。 */
export async function touchWebSession(id: string, expires: number): Promise<void> {
  await AppDataSource.getRepository(WebAuthSession).createQueryBuilder().update()
    .set({ expires_at: expires })
    .where('id_hash = :id AND expires_at > :now AND expires_at < :threshold', { id, now: Date.now(), threshold: expires - 60_000 })
    .execute();
}

export async function deleteWebSession(id: string): Promise<void> {
  await AppDataSource.getRepository(WebAuthSession).delete({ id_hash: id });
}
