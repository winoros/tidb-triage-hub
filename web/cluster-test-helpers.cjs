const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

module.exports = function loadClusterModel(ctx) {
  const html = fs.readFileSync(require.resolve('./index.html'), 'utf8');
  const start = html.indexOf('  var RECORD_BY_NUM = {};');
  const end = html.indexOf('  // End of cluster model', start);
  assert.ok(start >= 0 && end > start);
  vm.runInContext(html.slice(start, end), ctx);
};
