#!/bin/bash
# one language per call; every run uses the plain command in $CMD
P=$(cd "$(dirname "$0")" && pwd); L=$1
D="docker run --rm --network none -v $P/adapters:/ad:ro -w /w -u $(id -u):$(id -g) -e HOME=/tmp"
r(){ echo "-- $1"; shift; timeout 100 "$@" 2>&1; }
case $L in
py) D="$D -v $P/py:/w python:3.13-slim"; I="env PATH=/w/.venv/bin:/usr/local/bin:/usr/bin:/bin"
 f='PASSED|deselected|passed|rror'
 r normal+report $D $I PYTEST_ADDOPTS='-v --junitxml=/w/r.xml' pytest | grep -E "$f"; grep -o '<testcase [^>]*' $P/py/r.xml
 r skip-exact $D $I PYTEST_ADDOPTS='-v --deselect test_a.py::test_same' pytest | grep -E "$f"
 seq -f 'test_a.py::test_x%06g' 1 20000 | sed 's/^/--deselect=/' > $P/adapters/longpy; echo '--deselect=test_a.py::test_same' >> $P/adapters/longpy
 r list-in-file-20001 $D $I PYTEST_ADDOPTS='-v @/ad/longpy' pytest | grep -E "$f"
 r which-files-per-test $D $I PYTEST_ADDOPTS='--cov=. --cov-context=test' pytest | tail -1
 $D $I python - <<'X'
import coverage; d=coverage.CoverageData('/w/.coverage'); d.read()
for f in sorted(d.measured_files()): print('  ',f, sorted({c for v in d.contexts_by_lineno(f).values() for c in v if c}))
X
;;
jest) D="$D -v $P/js:/w -e NODE_OPTIONS=--require=/ad/jest.cjs"; f='✓|✕|^(PASS|FAIL|Tests:)|rror'
 r normal+report $D -e 'ADAPTER_ARGS=["--verbose","--json","--outputFile=/w/r.json"]' node:22-bookworm npm run -s jest | grep -E "$f"; python3 -c "import json;[print('  ',t['name'],a['fullName'],a['status']) for t in json.load(open('$P/js/r.json'))['testResults'] for a in t['assertionResults']]"
 r skip-file $D -e 'ADAPTER_ARGS=["--verbose","--filter=/ad/jestfilter.cjs"]' node:22-bookworm npm run -s jest | grep -E "$f"
 r which-files $D -e 'ADAPTER_ARGS=["--listTests","--findRelatedTests","src/a.js"]' node:22-bookworm npm run -s jest ;;
vitest) D="$D -v $P/js:/w -e NODE_OPTIONS=--require=/ad/jest.cjs"; f='✓|✗|Tests|rror'
 r normal+report $D -e 'ADAPTER_ARGS=["--reporter=verbose","--reporter=junit","--outputFile=/w/v.xml"]' node:22-bookworm npm run -s vitest | grep -E "$f"; grep -o '<testcase [^>]*' $P/js/v.xml
 r skip-file $D -e 'ADAPTER_ARGS=["--reporter=verbose","--exclude","test/a.test.js"]' node:22-bookworm npm run -s vitest | grep -E "$f" ;;
maven) D="$D -v $P/java:/w -e MAVEN_CONFIG=/w/.m2"; B="-o -Dmaven.repo.local=/w/.m2/r"; I=maven:3.9-eclipse-temurin-21; f='Tests run|ERROR|BUILD'
 r normal+report $D -e "MAVEN_ARGS=$B" $I mvn test | grep -E "$f"; grep -ho '<testcase [^>]*' $P/java/target/surefire-reports/*.xml
 rm -rf $P/java/target/surefire-reports; r skip-exact $D -e "MAVEN_ARGS=$B -Dsurefire.excludesFile=/ad/skipmvn" $I mvn test | grep -E "$f"; grep -ho '<testcase [^>]*' $P/java/target/surefire-reports/*.xml ;;
gradle) mkdir -p $P/gradle/.gh/init.d; cp $P/adapters/init.d/* $P/gradle/.gh/init.d/; D="$D -v $P/gradle:/w -e GRADLE_USER_HOME=/w/.gh"; I=gradle:8-jdk21; f='Task :test|BUILD|rror|wrong'
 rm -rf $P/gradle/build/test-results; r normal+report $D $I gradle --no-daemon --offline --console=plain test | grep -E "$f"; grep -ho '<testcase [^>]*' $P/gradle/build/test-results/test/*.xml
 r native-reuse $D $I gradle --no-daemon --offline --console=plain test | grep -E "$f"
 rm -rf $P/gradle/build/test-results; r skip-exact $D -e SKIP=1 $I gradle --no-daemon --offline --console=plain test | grep -E "$f"; grep -ho '<testcase [^>]*' $P/gradle/build/test-results/test/*.xml ;;
ruby) D="$D -v $P/ruby:/w -e GEM_HOME=/w/.gem"; I="ruby:3.4-slim /w/.gem/bin/rspec"; f='same|only|examples|rror'
 r normal+report $D -e SPEC_OPTS='--format documentation --format json --out /w/r.json' $I | grep -E "$f"; python3 -c "import json;[print('  ',e['file_path'],e['full_description'],e['status']) for e in json.load(open('$P/ruby/r.json'))['examples']]"
 r skip-exact $D -e SPEC_OPTS='--format documentation --require /ad/skip.rb' $I | grep -E "$f|^[ab]$" ;;
rust) D="$D -v $P/rust:/w -e CARGO_HOME=/w/.cargo"; I="rust:1-slim cargo test --offline"; f='^test |Running|rror'
 r normal $D $I | grep -E "$f"
 r skip-exact $D -e CARGO_TARGET_X86_64_UNKNOWN_LINUX_GNU_RUNNER=/ad/cargo-run $I | grep -E "$f" ;;
php) D="$D -v $P/php:/w -e PHP_INI_SCAN_DIR=:/ad/php"; I="php:8.4-cli vendor/bin/phpunit --testdox tests"; f='✔|✘|OK|rror|nknown'
 r normal+report $D -e 'ADAPTER_ARGS=["--log-junit","/w/r.xml"]' $I | grep -E "$f"; grep -o '<testcase [^>]*' $P/php/r.xml
 r skip-exact $D -e 'ADAPTER_ARGS=["--exclude-filter","/^ATest::testSame$/"]' $I | grep -E "$f" ;;
dotnet) D="$D -v $P/dotnet:/w -e DOTNET_CLI_TELEMETRY_OPTOUT=1 -e NUGET_PACKAGES=/w/.nuget -e DOTNET_NOLOGO=1"; I="mcr.microsoft.com/dotnet/sdk:9.0 dotnet test"; f='Passed|Failed|rror|Results'
 rm -rf $P/dotnet/TestResults; r normal+report $D -e VSTestLogger=trx $I | grep -E "$f"; grep -ho 'testName="[^"]*"' $P/dotnet/TestResults/*.trx
 r skip-exact $D -e VSTestTestCaseFilter='FullyQualifiedName!=ATest.Same' -e VSTestLogger='console%3Bverbosity=detailed' $I | grep -E "$f" ;;
esac
