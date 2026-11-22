import { Column, Entity, PrimaryColumn } from 'typeorm';

/** 管理会话以随机 ID 的摘要为主键，避免数据库保存浏览器持有的凭证。 */
@Entity('web_auth_sessions')
export class WebAuthSession {
  @PrimaryColumn('text')
  id_hash!: string;

  @Column('text')
  data!: string;

  @Column('integer')
  expires_at!: number;
}
