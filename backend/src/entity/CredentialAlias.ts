import { Column, Entity, PrimaryColumn } from 'typeorm';

/** 凭据哈希与用户设置的显示名称，密钥本身不存入此表。 */
@Entity('credential_aliases')
export class CredentialAlias {
  @PrimaryColumn('text')
  hash!: string;

  @Column('text')
  alias!: string;
}
