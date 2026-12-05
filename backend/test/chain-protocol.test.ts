import assert from 'node:assert/strict';
import { parseChainRequest, removeChainHeaders } from '../src/chain-protocol';

const trace = '0123456789abcdef0123456789abcdef';
const valid = ['X-Ssei-Protocol', '1', 'X-Ssei-Trace', `${trace}:2`, 'X-Ssei-Hop', '1'];
assert.deepEqual(parseChainRequest(valid), { traceId: `${trace}:2`, hop: 1 });
for (const raw of [
  [...valid, 'x-ssei-trace', trace],
  ['x-ssei-protocol', '2', 'x-ssei-trace', trace, 'x-ssei-hop', '0'],
  ['x-ssei-protocol', '1', 'x-ssei-trace', `${trace}:0`, 'x-ssei-hop', '0'],
  ['x-ssei-protocol', '1', 'x-ssei-trace', trace, 'x-ssei-hop', '01'],
  ['x-ssei-protocol', '1', 'x-ssei-trace', trace, 'x-ssei-hop', '9007199254740992'],
]) assert.equal(parseChainRequest(raw), undefined);
const headers: Record<string, unknown> = { 'X-Ssei-Trace': trace, 'x-ssei-node': 'server', 'content-type': 'application/json' };
removeChainHeaders(headers);
assert.deepEqual(headers, { 'content-type': 'application/json' });
