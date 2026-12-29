// Jest 30 wants paths, 29 and older wanted {test: path}
const fs=require('fs');const skip=new Set(fs.readFileSync('/ad/skipfiles','utf8').split('\n').filter(Boolean));
const v=+require(require.resolve('jest/package.json',{paths:[process.cwd()]})).version.split('.')[0];
module.exports=paths=>({filtered:paths.filter(p=>!skip.has(p)).map(t=>v>=30?t:({test:t}))});
