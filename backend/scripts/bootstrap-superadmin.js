const mongoose = require('mongoose');
const readline = require('readline/promises');
const { Writable } = require('stream');
const { AdminAccount } = require('../adminModels');
const { createInitialSuperadmin } = require('../adminAuth');

async function hiddenQuestion(label) {
  process.stdout.write(label);
  const output = new Writable({ write(chunk, encoding, done) { done(); } });
  const prompt = readline.createInterface({ input: process.stdin, output, terminal: true });
  try { return await prompt.question(''); }
  finally { prompt.close(); process.stdout.write('\n'); }
}
async function main() {
  if (!process.stdin.isTTY) throw new Error('Запустите команду в интерактивном терминале. Пароли не передаются через аргументы командной строки.');
  // Explicitly isolated default; never fall back to an IP from deployment files.
  const uri = process.env.MONGO_URI || 'mongodb://127.0.0.1:27019/tg_const_admin_local';
  await mongoose.connect(uri, { serverSelectionTimeoutMS: 5000 });
  await AdminAccount.init();
  if (await AdminAccount.exists({})) throw new Error('Первый пользователь уже существует. Добавьте остальных через админпанель.');
  const prompt = readline.createInterface({ input: process.stdin, output: process.stdout });
  const login = await prompt.question('Логин суперадминистратора: ');
  const name = await prompt.question('Имя: ');
  prompt.close();
  const password = await hiddenQuestion('Пароль (12–128 символов, ввод скрыт): ');
  const confirmation = await hiddenQuestion('Повторите пароль: ');
  if (password !== confirmation) throw new Error('Пароли не совпадают.');
  await createInitialSuperadmin(AdminAccount, { login, name, password });
  console.log('Суперадминистратор создан. Можно войти в админпанель.');
}
main().catch(err => { console.error(err.code === 11000 ? 'Учётная запись уже существует.' : err.message); process.exitCode = 1; })
  .finally(() => mongoose.disconnect());
