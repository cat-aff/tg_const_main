#!/bin/bash

echo "🔍 Диагностика производительности бота"

# Проверяем статус контейнеров
echo "📊 Статус контейнеров:"
docker compose ps

echo ""
echo "💾 Использование ресурсов:"
docker stats --no-stream

echo ""
echo "📝 Последние логи бэкенда:"
docker compose logs --tail=20 backend

echo ""
echo "🔧 Проверяем размер файлов данных:"
ls -lh backend/*.json backend/uploads/ backend/promocodes/ 2>/dev/null || echo "Файлы не найдены"

echo ""
echo "🌐 Проверяем доступность API:"
time docker compose exec -T backend wget -qO- http://127.0.0.1:3001/api/health || echo "API не подтвердил готовность"

echo ""
echo "📈 Проверяем процессы бэкенда:"
docker compose top backend || echo "Не удалось проверить процессы"

echo ""
echo "🔍 Проверяем использование памяти в контейнере:"
docker compose exec -T backend cat /proc/meminfo | head -5 || echo "Не удалось проверить память"

echo "✅ Диагностика завершена" 