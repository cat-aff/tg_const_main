// Read registrations without starting server.js, booting bots or connecting to Mongo.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const express = require('express');
const { createAdminAuth } = require('../adminAuth');
const { registerLoyaltyJobRoutes } = require('../loyaltyJobs');

const read = file => fs.readFileSync(path.resolve(__dirname, '..', file), 'utf8');
const server = read('server.js');
const list = [];
const add = (method, route) => list.push(method.toUpperCase() + ' ' + route.replace(/\/$/, ''));

// The legacy monolith binds literal routes at import time. Fail on any new
// dynamic registration until the inventory can account for it.
for (const [, method, argument] of server.matchAll(/^\s*app\.(get|put|post|patch|delete|head|options|all|route)\(\s*([^,]+)/gm)) {
  const match = argument.match(/^['"]([^'"]+)['"]$/);
  assert(match, 'Untracked registration ' + argument);
  add(method, match[1]);
}

function collect(prefix, router) {
  for (const { route } of router.stack) {
    if (!route) continue;
    for (const method of Object.keys(route.methods)) add(method, prefix + route.path);
  }
}
const modules = {
  createAdminReportRouter: '../adminReportRoutes',
  createAdminVoucherRouter: '../adminVoucherRoutes',
  createStudioLoyaltyRouter: '../studioLoyalty',
  createStudioRouter: '../studioRoutes',
  createApproverSettingsRouter: '../approverSettings',
};
for (const [, prefix, factory] of server.matchAll(/app\.use\(['"]([^'"]+)['"],\s*(create\w+Router)\(/g)) {
  assert(modules[factory], 'Untracked router ' + factory);
  collect(prefix, require(modules[factory])[factory]({}));
}
assert(server.includes('adminAuth.install(app)'));
const auth = createAdminAuth({ allowedOrigins: ['http://localhost'], secret: 'x'.repeat(32) });
auth.install({ disable() {}, use(prefix, router) {
  if (router?.stack) collect(prefix, router);
}});
assert(server.includes('registerLoyaltyJobRoutes(app,'));
const jobs = express.Router();
registerLoyaltyJobRoutes(jobs, {});
collect('', jobs);

const updates = [...read('botProcess.js').matchAll(/^\s*bot\.(command|on)\(([^,]+),/gm)]
  .map(([, method, argument]) => 'TELEGRAM ' + method + ' ' + argument);
const inventory = [...list.sort(), ...updates.sort()].join('\n') + '\n';
const reference = path.resolve(__dirname, '../../backend-go/contracts/node-routes.txt');
if (process.argv.includes('--write')) {
  fs.mkdirSync(path.dirname(reference), { recursive: true });
  fs.writeFileSync(reference, inventory);
} else {
  assert.equal(inventory, fs.readFileSync(reference, 'utf8').replace(/\r\n/g, '\n'),
    'API or Telegram registrations changed. Review migration coverage before updating node-routes.txt.');
}
console.log(new Set(list).size + ' unique HTTP routes, ' + list.length + ' registrations, ' + updates.length + ' Telegram handlers.');
