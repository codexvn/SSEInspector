import { createHash, randomBytes, randomUUID, timingSafeEqual } from 'node:crypto';
import fs from 'node:fs';

interface StoredClient {
  id: string;
  name: string;
  tokenHash: string;
  createdAt: string;
}

/** 客户端列表不返回认证令牌或其哈希。 */
export interface ClientSyncIdentity {
  id: string;
  name: string;
  createdAt: string;
}

/** 同步接入凭据与模型凭据分离；文件仅保存令牌的 SHA-256 哈希。 */
export class ClientSyncRegistry {
  private clients: StoredClient[] = [];

  constructor(private readonly filePath: string) {
    let content: string;
    try {
      content = fs.readFileSync(filePath, 'utf8');
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code === 'ENOENT') return;
      throw new Error('读取客户端认证配置失败', { cause: error });
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(content);
    } catch (error) {
      // 配置文件由本机管理员维护，SyntaxError 消息不含凭据，可以进入 cause 链。
      throw new Error('客户端认证配置格式无效', { cause: error });
    }
    if (!parsed || typeof parsed !== 'object' || (parsed as { version?: unknown }).version !== 1 ||
        !Array.isArray((parsed as { clients?: unknown }).clients)) {
      throw new Error('客户端认证配置格式无效');
    }
    const clients = (parsed as { clients: unknown[] }).clients;
    const ids = new Set<string>();
    const hashes = new Set<string>();
    for (const item of clients) {
      if (!item || typeof item !== 'object') throw new Error('客户端认证配置格式无效');
      const client = item as Partial<StoredClient>;
      if (typeof client.id !== 'string' || !client.id || typeof client.name !== 'string' ||
          typeof client.createdAt !== 'string' || typeof client.tokenHash !== 'string' ||
          !/^[a-f0-9]{64}$/.test(client.tokenHash) || ids.has(client.id) || hashes.has(client.tokenHash)) {
        throw new Error('客户端认证配置格式无效');
      }
      ids.add(client.id);
      hashes.add(client.tokenHash);
      this.clients.push(client as StoredClient);
    }
  }

  list(): ClientSyncIdentity[] {
    return this.clients.map(({ id, name, createdAt }) => ({ id, name, createdAt }));
  }

  create(name: string): { client: ClientSyncIdentity; token: string } {
    if (typeof name !== 'string' || !name.trim()) throw new Error('客户端名称不能为空');
    const token = randomBytes(32).toString('base64url');
    const client: StoredClient = {
      id: randomUUID(), name: name.trim(), tokenHash: createHash('sha256').update(token).digest('hex'),
      createdAt: new Date().toISOString(),
    };
    this.save([...this.clients, client]);
    return { client: { id: client.id, name: client.name, createdAt: client.createdAt }, token };
  }

  revoke(id: string): boolean {
    const next = this.clients.filter(client => client.id !== id);
    if (next.length === this.clients.length) return false;
    this.save(next);
    return true;
  }

  authenticate(authorization: string | undefined): string | null {
    const authorizationMatch = authorization?.match(/^Bearer[ \t]+([A-Za-z0-9_-]+)$/i);
    return authorizationMatch ? this.authenticateToken(authorizationMatch[1]) : null;
  }

  /** 通过独立请求头认证本机客户端；令牌格式与同步接口一致。 */
  authenticateToken(token: string): string | null {
    if (!/^[A-Za-z0-9_-]+$/.test(token)) return null;
    const digest = createHash('sha256').update(token).digest();
    let match: string | null = null;
    for (const client of this.clients) {
      if (timingSafeEqual(digest, Buffer.from(client.tokenHash, 'hex'))) match = client.id;
    }
    return match;
  }

  private save(clients: StoredClient[]): void {
    const temp = `${this.filePath}.${randomUUID()}.tmp`;
    let fd: number | undefined;
    try {
      fd = fs.openSync(temp, 'wx', 0o600);
      fs.writeFileSync(fd, JSON.stringify({ version: 1, clients }));
      fs.fsyncSync(fd);
      fs.closeSync(fd);
      fd = undefined;
      fs.renameSync(temp, this.filePath);
      this.clients = clients;
    } catch (error) {
      const failures: unknown[] = [error];
      if (fd !== undefined) {
        try { fs.closeSync(fd); } catch (closeError) {
          failures.push(closeError);
        }
      }
      try { fs.unlinkSync(temp); } catch (cleanupError) {
        if ((cleanupError as NodeJS.ErrnoException).code !== 'ENOENT') {
          failures.push(cleanupError);
        }
      }
      if (failures.length > 1) throw new AggregateError(failures, '保存客户端认证配置或清理资源失败');
      throw new Error('保存客户端认证配置失败', { cause: error });
    }
  }
}
