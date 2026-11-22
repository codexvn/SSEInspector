import { Column, Entity, PrimaryColumn } from 'typeorm';

/** 管理密码的派生指纹用于密码变更时撤销已有会话。 */
@Entity('web_auth_metadata')
export class WebAuthMetadata {
  @PrimaryColumn('text')
  id!: string;

  @Column('text')
  password_fingerprint!: string;
}
