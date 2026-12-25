// Run the Linux account integration suite from a Windows or Linux checkout.
// Needs local Go dependencies and the golang:1.24-bookworm runtime image.
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const root = path.resolve(__dirname, '..');
const packages = [
  'account', 'dumpclient', 'login', 'catalog', 'launch', 'export', 'runtime',
  'cmd/wmpf-launch', 'cmd/wmpf-session', 'cmd/wmpf-mcp',
];
const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'wmpf-account-tests-'));
const binaries = packages.map(pkg => path.join(temp, `${path.basename(pkg)}.test`));

function run(program, args, env = process.env) {
  const result = spawnSync(program, args, { cwd: root, env, stdio: 'inherit' });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(`${program} exited with ${result.status ?? result.signal}`);
}

try {
  run('go', ['test', '-mod=readonly', '-c', '-o', temp + path.sep, ...packages.map(p => `./${p}`)], {
    ...process.env, GOOS: 'linux', GOARCH: 'amd64', CGO_ENABLED: '0', GOPROXY: 'off',
    GOTOOLCHAIN: 'auto', GOWORK: 'off',
  });
  for (const [i, pkg] of packages.entries()) {
    const binary = binaries[i];
    if (!fs.statSync(binary).isFile()) throw new Error(`Missing test binary for ${pkg}`);
    console.log(`Testing ${pkg}`);
    run('docker', [
      'run', '--rm', '--pull=never', '--platform=linux/amd64', '--network=none', '--read-only',
      '--tmpfs', '/tmp:exec,mode=1777', '-e', 'HOME=/tmp', '-e', 'WXAPKG_REMOTE_HOME=/tmp/accounts',
      '-v', `${binary}:/tests/suite:ro`,
      '-v', `${path.join(root, 'contract/tools.json')}:/work/contract/tools.json:ro`,
      '-v', `${path.join(root, 'testdata/fakehost.py')}:/work/testdata/fakehost.py:ro`,
      '-w', `/work/${pkg}`, 'golang:1.24-bookworm', '/tests/suite', '-test.timeout=55s',
    ]);
  }
  console.log(`Passed ${packages.length} Linux packages`);
} finally {
  for (const binary of binaries) fs.rmSync(binary, { force: true });
  fs.rmdirSync(temp);
}
