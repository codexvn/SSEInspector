import { Column, Entity, JoinColumn, ManyToOne, PrimaryColumn } from 'typeorm';
import { RequestEntity } from './RequestEntity';

/** 压缩响应的线上原始字节，与展示使用的解压文本分开保存。 */
@Entity('raw_responses')
export class RawResponse {
  @PrimaryColumn('text')
  request_id!: string;

  @Column('blob')
  body!: Buffer;

  @ManyToOne(() => RequestEntity, { onDelete: 'CASCADE' })
  @JoinColumn({ name: 'request_id' })
  request!: RequestEntity;
}
