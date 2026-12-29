// only Jest's own command line gets options; its workers and other node programs don't
const p=process.argv[1]||'';
if(/[\\/]jest(\.js)?$/.test(p)) process.argv.push(...JSON.parse(process.env.ADAPTER_ARGS||'[]'));
if(/[\\/]vitest(\.mjs)?$/.test(p)) process.argv.push(...JSON.parse(process.env.ADAPTER_ARGS||'[]'));
