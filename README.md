# CategorizeTasks

Webhook em Go (Vercel) que imita o "auto-fill" do Notion: quando o título ou a
descrição de uma página de uma database muda, pede ao Claude Haiku 5.5 uma
categoria e preenche um campo `select`.

## Como funciona

1. O Notion manda `page.created` / `page.properties_updated` para `/api/webhook`.
2. O handler valida a assinatura (`X-Notion-Signature`, HMAC-SHA256 com o
   `verification_token`).
3. Busca a página. Em `properties_updated`, só segue se o título ou a descrição
   estiverem em `updated_properties`. Isso também evita loop, porque a nossa
   própria escrita na categoria gera um evento que só lista a categoria.
4. Lê as opções do `select` direto do schema da database (data source). Para
   mudar as categorias, basta editar as opções no Notion. A descrição de cada
   opção, se existir, também vai para o modelo.
5. Chama o `claude-haiku-5-5` com structured output (um `enum` com as opções),
   então a resposta é sempre uma categoria válida.
6. Atualiza o `select`, a não ser que a categoria já seja a mesma.

Falhas temporárias (429/5xx, timeout) retornam 503, e o Notion reenvia o
evento. Erros de configuração são logados e respondidos com 200, para o Notion
não ficar reenviando.

## Setup

1. **Integração Notion:** crie uma em <https://www.notion.so/profile/integrations>,
   copie o token e compartilhe a database com ela (`...` > Connections).
2. **Database:** precisa de um título, de uma propriedade de texto
   `Description` e de um `select` ou `multi_select` `Category` com as opções.
   Em um `multi_select`, a página fica só com a categoria escolhida (os outros
   valores são substituídos). Se as suas
   propriedades tiverem outros nomes, ajuste
   [`NOTION_DESCRIPTION_PROPERTY` e `NOTION_CATEGORY_PROPERTY`](#variáveis-de-ambiente).
3. **Deploy:**
   ```bash
   vercel link
   vercel env add NOTION_TOKEN
   vercel env add ANTHROPIC_API_KEY
   vercel env add NOTION_DATABASE_ID        # opcional
   vercel --prod
   ```
4. **Webhook:** na aba *Webhooks* da integração, crie uma assinatura para
   `https://<seu-app>.vercel.app/api/webhook` com os eventos `page.created` e
   `page.properties_updated`.
5. **Verificação:** o Notion manda um `verification_token`, que aparece nos
   logs (`vercel logs` ou no dashboard) como `notion verification_token: ...`.
   Cole o token no Notion para ativar a assinatura e salve como secret:
   ```bash
   vercel env add NOTION_WEBHOOK_SECRET
   vercel --prod
   ```
   Até essa variável existir, todos os eventos são rejeitados com 401. Só o
   pedido de verificação é aceito.

   Depois que ela existe, um `verification_token` sem assinatura também é
   rejeitado e não aparece nos logs. Para verificar de novo (nova assinatura
   ou *Resend token*), remova a variável e faça o redeploy antes:
   ```bash
   vercel env rm NOTION_WEBHOOK_SECRET production && vercel --prod
   ```

## Variáveis de ambiente

| Variável | Obrigatória | Padrão | Para que serve |
| --- | --- | --- | --- |
| `NOTION_TOKEN` | sim | | Secret da integração do Notion. |
| `ANTHROPIC_API_KEY` | sim | | Chave da API da Anthropic. |
| `NOTION_DESCRIPTION_PROPERTY` | não | `Description` | Nome da propriedade de texto que descreve a página. Mudar essa propriedade dispara a classificação (junto com o título). |
| `NOTION_CATEGORY_PROPERTY` | não | `Category` | Nome da propriedade `select` onde a categoria é escrita e de onde as opções são lidas. |
| `NOTION_FALLBACK_CATEGORY` | não | `Não encontrado` | Categoria gravada quando o modelo não encontra encaixe. |
| `NOTION_DATABASE_ID` | não | | Se definido, só processa páginas dessa database. |
| `NOTION_WEBHOOK_SECRET` | sim, após a verificação | | `verification_token` do Notion. Sem ele, todos os eventos são rejeitados. |
| `WEBHOOK_PAUSED` | não | | `true` descarta os eventos (ver [Pausar](#pausar)). |
| `DRY_RUN` | não | | `true` liga o [modo dry-run](#dry-run-só-contar-tokens). |
| `MONGODB_URI` | não | | Liga o registro de uso por evento. Sem ela, nada é salvo. |
| `MONGODB_DB` | não | `categorize` | Database do MongoDB. |
| `MONGODB_COLLECTION` | não | `usage` | Collection do MongoDB. |

Os nomes das propriedades precisam bater exatamente com os do Notion
(maiúsculas e acentos contam). Na Vercel, mudar uma variável só vale depois de
um redeploy (`vercel --prod`).

## Dry-run: só contar tokens

Com `DRY_RUN=true`, o webhook **não chama o Haiku para classificar e não
escreve no `select`**. Ele faz só a chamada gratuita `count_tokens` e salva a
estimativa de uso no MongoDB. Serve para medir quanto custaria classificar as
páginas antes de ligar de verdade.

- Tokens de entrada são exatos (vêm do `count_tokens`).
- Tokens de saída são estimados, já que a classificação não roda.
- Os registros só são salvos se `MONGODB_URI` estiver definida. Sem ela, o
  dry-run não deixa nenhum rastro além dos logs.
- Cada registro usa o ID do evento do Notion como `_id`, então reenvios
  sobrescrevem em vez de duplicar, e fica marcado como dry-run.

```bash
vercel env add DRY_RUN production   # valor: true
vercel --prod
# para classificar de verdade:
vercel env rm DRY_RUN production && vercel --prod
```

## Pausar

Com `WEBHOOK_PAUSED=true`, o webhook responde 200 e descarta os eventos, sem
chamar o Notion nem o modelo. Os eventos recebidos nesse período se perdem
(não ficam numa fila). Na Vercel, a variável só vale depois de um redeploy:

```bash
vercel env add WEBHOOK_PAUSED production   # valor: true
vercel --prod
# para retomar:
vercel env rm WEBHOOK_PAUSED production && vercel --prod
```

## Desenvolvimento local

```bash
cp .env.example .env   # preencha
set -a; . ./.env; set +a
go run ./cmd/local     # http://localhost:8080/api/webhook
ngrok http 8080        # URL pública para o Notion
go test ./...
```

## Licença

[MIT](LICENSE)
