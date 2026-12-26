"""One language per run: record what tests need, change something, skip by rule, run the usual command."""
import subprocess,sys,os,json,re,ast,shutil,pathlib,xml.etree.ElementTree as ET
P=pathlib.Path(__file__).resolve().parent; L=sys.argv[1]; W=P/'flow'/L
SRC={'py':'py','jest':'js','ruby':'ruby','java':'java','rust':'rust','php':'php'}[L]
shutil.rmtree(W,ignore_errors=True); shutil.copytree(P/SRC,W,symlinks=True)
AD=P/'flow'/(L+'-ad'); shutil.rmtree(AD,ignore_errors=True); shutil.copytree(P/'adapters',AD)
def d(img,cmd,env={}):
    a=['docker','run','--rm','--network','none','-v',f'{W}:/w','-v',f'{AD}:/ad:ro','-w','/w','-u',f'{os.getuid()}:{os.getgid()}','-e','HOME=/tmp']
    for k,v in env.items(): a+=['-e',f'{k}={v}']
    r=subprocess.run(a+[img]+cmd,capture_output=True,text=True,timeout=120); return r.returncode,r.stdout+r.stderr
def select(needs,changed):
    """The whole rule: skip only what is known not to need any changed file."""
    known=set().union(*needs.values())
    if any(c not in known for c in changed): return [],'a changed file no test is known to need: skip nothing'
    s=[t for t,n in needs.items() if not n & set(changed)]
    if len(s)==len(needs): s=s[1:]
    return s,''
# --- per language: needs() reads native information; run(skip) sets options only
if L=='py':
    IMG='python:3.13-slim'; PATH='/w/.venv/bin:/usr/local/bin:/usr/bin:/bin'
    def imports(f,seen):
        if f in seen or not (W/f).exists(): return seen
        seen.add(f)
        for n in ast.walk(ast.parse((W/f).read_text())):
            m=[]
            if isinstance(n,ast.Import): m=[x.name for x in n.names]
            if isinstance(n,ast.ImportFrom): m=[n.module]+[f'{n.module}.{x.name}' for x in n.names]
            for x in m:
                q=x.replace('.','/')
                for c in (q+'.py',q+'/__init__.py'):
                    if (W/c).exists(): imports(c,seen)
        return seen
    def needs():
        d(IMG,['pytest'],{'PATH':PATH,'PYTEST_ADDOPTS':'--cov=. --cov-context=test'})
        o=subprocess.run(['docker','run','-i','--rm','--network','none','-v',f'{W}:/w','-w','/w','-u',f'{os.getuid()}:{os.getgid()}',IMG,'.venv/bin/python','-c','''
import coverage,json;d=coverage.CoverageData("/w/.coverage");d.read();r={}
for f in d.measured_files():
  for v in d.contexts_by_lineno(f).values():
    for c in v:
      if c: r.setdefault(c.split("|")[0],[]).append(f[3:])
print(json.dumps(r))'''],capture_output=True,text=True).stdout
        return {t:set(v)|imports(t.split('::')[0],set()) for t,v in json.loads(o).items()}
    def run(skip): 
        (AD/'l').write_text('\n'.join('--deselect='+s for s in skip)+'\n'); (W/'r.xml').unlink(missing_ok=True)
        c,o=d(IMG,['pytest'],{'PATH':PATH,'PYTEST_ADDOPTS':'--junitxml=/w/r.xml'+(' @/ad/l' if skip else '')})
        return c,junit([W/'r.xml'])
    A,B,NEW=('lib/a.py','lib/b.py',('test_c.py','def test_new(): pass\n')); BREAK='def f(): return 99\n'; SRCB='test_b'
if L=='jest':
    IMG='node:22-bookworm'; N={'NODE_OPTIONS':'--require=/ad/jest.cjs'}
    def needs():
        n={}
        for f in ['src/a.js','src/b.js','test/a.test.js','test/b.test.js']:
            _,o=d(IMG,['npm','run','-s','jest'],{**N,'ADAPTER_ARGS':json.dumps(['--listTests','--findRelatedTests',f])})
            for t in o.split(): n.setdefault(t[3:],set()).add(f)
        return n
    def run(skip):
        (AD/'skipfiles').write_text('\n'.join('/w/'+s for s in skip)); (W/'r.json').unlink(missing_ok=True)
        c,o=d(IMG,['npm','run','-s','jest'],{**N,'ADAPTER_ARGS':json.dumps(['--json','--outputFile=/w/r.json','--filter=/ad/jestfilter.cjs'])})
        return c,{t['name'][3:]+' '+a['fullName']:a['status'] for t in json.load(open(W/'r.json'))['testResults'] for a in t['assertionResults']}
    A,B,NEW=('src/a.js','src/b.js',('test/c.test.js','test("new",()=>{})\n')); BREAK='exports.f=()=>99\n'; SRCB='b.test'
if L=='ruby':
    IMG='ruby:3.4-slim'; E={'GEM_HOME':'/w/.gem'}
    (AD/'edges.rb').write_text('''require "coverage"; require "json"; Coverage.start; E=Hash.new{|h,k|h[k]=[]}; T={}
module Kernel; alias o_req require; def require(x); c=caller_locations(1,1)[0]&.absolute_path; r=o_req(x)
 if c&.start_with?("/w/") && !c.start_with?("/w/.gem"); p=File.expand_path(x.end_with?(".rb") ? x : x+".rb"); E[c]<<p if File.exist?(p); end; r; end; end
RSpec.configure{|c| c.around(:each){|e| b=Coverage.peek_result; e.run; a=Coverage.peek_result
 T["#{e.metadata[:file_path]} #{e.full_description}"]=a.select{|f,l| f.start_with?("/w/") && !f.start_with?("/w/.gem") && l!=b[f]}.keys}
 c.after(:suite){File.write("/w/needs.json",{e:E,t:T}.to_json)}}''')
    def needs():
        d(IMG,['/w/.gem/bin/rspec'],{**E,'SPEC_OPTS':'--require /ad/edges.rb'}); j=json.load(open(W/'needs.json'))
        def close(f,s):
            if f not in s: s.add(f); [close(x,s) for x in j['e'].get(f,[])]
            return s
        return {t:{x[3:] for x in set(v)|close('/w/'+t.split(' ')[0][2:],set())} for t,v in j['t'].items()}
    def run(skip):
        (AD/'skiprb').write_text('\n'.join(skip)+'\n')
        c,o=d(IMG,['/w/.gem/bin/rspec'],{**E,'SPEC_OPTS':'--format json --out /w/r.json --require /ad/skip.rb'})
        return c,{e['file_path']+' '+e['full_description']:e['status'] for e in json.load(open(W/'r.json'))['examples']}
    (W/'spec/b_spec.rb').write_text((W/'spec/b_spec.rb').read_text().replace('expect(1).to eq 1','expect(X_b).to eq 1'))
    A,B,NEW=('lib/a.rb','lib/b.rb',('spec/c_spec.rb','RSpec.describe("c"){it("new"){}}\n')); BREAK='X_b=99\n'; SRCB='b_spec'
if L=='java':
    IMG='maven:3.9-eclipse-temurin-21'; E={'MAVEN_CONFIG':'/w/.m2'}; BO='-o -q -Dmaven.repo.local=/w/.m2/r'
    def needs():
        d(IMG,['mvn','test'],{**E,'MAVEN_ARGS':BO}); g={}
        _,o=d(IMG,['jdeps','-v','-cp','target/classes','target/classes','target/test-classes'])
        for m in re.finditer(r'^ +(p\.\w+) +-> (p\.\w+) ',o,re.M): g.setdefault(m[1],set()).add(m[2])
        def f(c): return ('src/test/java/' if c.endswith('Test') else 'src/main/java/')+c.replace('.','/')+'.java'
        def close(c,s):
            if c not in s: s.add(c); [close(x,s) for x in g.get(c,())]
            return s
        return {f'{c}#{m}':{f(x) for x in close(c,set())} for c in g if c.endswith('Test') for m in re.findall(r'void (\w+)\(',(W/f(c)).read_text())}
    def run(skip):
        (AD/'skipmvn').write_text('\n'.join('**/'+s.split('#')[0].split('.')[-1]+'.java#'+s.split('#')[1] for s in skip)+'\n')
        shutil.rmtree(W/'target/surefire-reports',ignore_errors=True)
        c,o=d(IMG,['mvn','test'],{**E,'MAVEN_ARGS':BO+(' -Dsurefire.excludesFile=/ad/skipmvn' if skip else '')})
        return c,junit((W/'target/surefire-reports').glob('*.xml'))
    A,B,NEW=('src/main/java/p/A.java','src/main/java/p/B.java',('src/test/java/p/CTest.java','package p; class CTest { @org.junit.jupiter.api.Test void fresh(){} }')); BREAK='package p; public class B { public static int f(){return 99;} }'; SRCB='p.BTest'
if L=='rust':
    IMG='rust:1-slim'; E={'CARGO_HOME':'/w/.cargo'}
    # two crates: a Rust test program needs every file of its crate and of the crates it uses
    for x in 'ab':
        (W/f'c{x}/src').mkdir(parents=True); (W/f'c{x}/tests').mkdir(); (W/f'c{x}/Cargo.toml').write_text(f'[package]\nname="c{x}"\nversion="0.1.0"\nedition="2021"\n')
        (W/f'c{x}/src/lib.rs').write_text('pub fn f()->i32{1}\n'); (W/f'c{x}/tests/t{x}.rs').write_text(f'#[test] fn same(){{assert_eq!(c{x}::f(),1)}}\n')
    for x in ('src','tests'): shutil.rmtree(W/x)
    (W/'Cargo.lock').unlink(missing_ok=True); shutil.rmtree(W/'target',ignore_errors=True); (W/'Cargo.toml').write_text('[workspace]\nmembers=["ca","cb"]\nresolver="2"\n')
    def needs():
        m=json.loads(d(IMG,['cargo','metadata','--offline','--format-version','1'],E)[1].split('\n')[-2 if False else 0] or '{}'); ps={p['name']:p for p in m['packages']}
        def close(n,s):
            if n in ps and n not in s: s.add(n); [close(x['name'],s) for x in ps[n]['dependencies']]
            return s
        def files(n): r=pathlib.Path(ps[n]['manifest_path']).parent.relative_to('/w'); return {str(f.relative_to(W)) for f in (W/r).rglob('*') if f.is_file()}
        return {t['name']:set().union(*(files(n) for n in close(p['name'],set()))) for p in ps.values() for t in p['targets'] if 'test' in t['kind']}
    def run(skip):
        (AD/'skiprust').write_text(''.join(f'{s} same\n' for s in skip))
        c,o=d(IMG,['cargo','test','--offline','--no-fail-fast'],{**E,'CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_RUNNER':'/ad/cargo-run'})
        r={};cur=''
        for l in o.split('\n'):
            m=re.search(r'Running (?:unittests )?(\S+)',l); cur=m[1] if m else cur
            m=re.match(r'test (\S+) \.\.\. (\w+)',l)
            if m: r[m[1]+str(len(r))]=m[2]
        return c,r
    A,B,NEW=('ca/src/lib.rs','cb/src/lib.rs',('cb/tests/tn.rs','#[test] fn fresh(){}\n')); BREAK='pub fn f()->i32{99}\n'; SRCB='FAILED'
if L=='php':
    IMG='proof-php'; C=['vendor/bin/phpunit','tests']; E={'PHP_INI_SCAN_DIR':':/ad/php'}
    (W/'src').mkdir()
    for x in 'AB': (W/f'src/{x}.php').write_text(f'<?php\nclass {x} {{\n  static function f() {{\n    return 1;\n  }}\n}}\n'); (W/f'tests/{x}Test.php').write_text(f'<?php use PHPUnit\\Framework\\TestCase; require_once __DIR__."/../src/{x}.php"; class {x}Test extends TestCase {{ function testSame(){{$this->assertSame(1,{x}::f());}} }}\n')
    def needs():
        d(IMG,C,{**E,'ADAPTER_ARGS':json.dumps(['--coverage-filter','src','--coverage-xml','/w/cx'])}); n={}
        for f in (W/'cx').rglob('*.php.xml'):
            for c in ET.parse(f).iter('{https://schema.phpunit.de/coverage/1.0}covered'): n.setdefault(c.get('by'),set()).add('src/'+str(f.relative_to(W/'cx'))[:-4])
        for t in n: n[t].add('tests/'+t.split('::')[0]+'.php')
        return n
    def run(skip):
        a=['--log-junit','/w/r.xml']+(['--exclude-filter','/^('+'|'.join(skip)+')$/'] if skip else [])
        c,o=d(IMG,C,{**E,'ADAPTER_ARGS':json.dumps(a)}); return c,junit([W/'r.xml'])
    A,B,NEW=('src/A.php','src/B.php',('tests/CTest.php','<?php class CTest extends PHPUnit\\Framework\\TestCase { function testNew(){$this->assertTrue(true);} }\n')); BREAK='<?php class B { static function f(){return 99;} }\n'; SRCB='BTest'
def junit(fs):
    r={}
    for f in fs:
        for c in ET.parse(f).iter('testcase'): r[f"{c.get('classname')} {c.get('name')}"]='failed' if any(x.tag in('failure','error') for x in c) else 'passed'
    return r
ok=lambda n,b: print(f"  {'PASS' if b else 'FAIL'}  {n}")
N_=needs(); print(L,'needs:',{k:sorted(v) for k,v in N_.items()})
c0,full=run([]); print('  full run:',c0,full)
old=(W/B).read_text(); (W/B).write_text(BREAK); s,_=select(N_,[B]); c,r=run(s); print('  skipped:',s,'-> ran',c,r)
ok('broken change is caught',c!=0 and any(('fail' in v.lower()) for k,v in r.items())); ok('fewer tests ran',0<len(r)<len(full)); (W/B).write_text(old)
(W/NEW[0]).write_text(NEW[1]); s,why=select(N_,[NEW[0]]); c,r=run(s); ok(f'new test runs ({why})',c==0 and len(r)==len(full)+1)
s,_=select(N_,[A]); c,r2=run(s); ok('new test runs even with a skip list',c==0 and any(re.search('new|fresh|New',k) for k in r2) and len(r2)<len(r)); (W/NEW[0]).unlink()
s,why=select(N_,['data.txt']); ok('unknown file skips nothing',s==[])
