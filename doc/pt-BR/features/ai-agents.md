# Acesso para Agentes de IA

Bonds expõe um endpoint interno do Model Context Protocol (MCP) em `/mcp`. Clientes de IA podem descobrir capacidades do Bonds, pesquisar dados do cofre, buscar recursos e executar operações `/api` existentes através das mesmas permissões de backend usadas pelo aplicativo web.

Isto não é um CLI e nem um processo de servidor MCP separado. O endpoint é executado dentro do backend Bonds existente e é implantado com o servidor Bonds normal.

## Endpoint

| Protocolo | URL | Transporte |
|-----------|-----|------------|
| MCP | `/mcp` | JSON-RPC sobre HTTP `POST` |

`GET /mcp` e `DELETE /mcp` retornam `405 Método Não Permitido`.

## Autenticação

Use a mesma autenticação Bearer da API REST:

```http
Authorization: Bearer <jwt-ou-token-de-acesso-pessoal>
```

Para integrações de agente de longa duração, crie um Token de Acesso Pessoal em **Configurações > Tokens de API** e use-o como token Bearer. Tokens começam com `bonds_`.

O endpoint MCP requer um usuário autenticado e ativado. Se a verificação de e-mail estiver ativada, o usuário também deve ter o e-mail verificado. Chamadas de ferramenta mantêm a identidade do chamador; permissões de cofre, administrador de conta e administrador de instância são aplicadas pelo middleware existente do backend.

## Ferramentas

| Ferramenta | Propósito |
|------------|-----------|
| `get_current_context` | Retorna o usuário autenticado e cofres acessíveis. |
| `discover_capabilities` | Lista ações `/api` registradas do Bonds que podem ser chamadas através de `execute_action`. |
| `describe_capability` | Retorna metadados para uma ação: resumo, método, caminho, parâmetros de caminho e de consulta, esquema do corpo da requisição e campos obrigatórios (do documento Swagger embutido). |
| `execute_action` | Executa uma ação `/api` registrada através da pilha de rotas Echo existente e permissões. |
| `search_bonds` | Pesquisa dentro de um cofre usando consultas estruturadas mais o índice de texto completo Bleve existente. |
| `fetch_resource` | Lê recursos `bonds://...` suportados com verificações de permissão de Visualizador. |

## Ferramentas de Tarefas

Tarefas comuns de CRM pessoal têm ferramentas próprias, para que o modelo não precise descobrir rotas da API. Cada escrita passa pela mesma rota `/api` usada pela aplicação web, com o token de quem chama, mantendo permissões, validação, feed e indexação de pesquisa. Um Visualizador pode pesquisar, mas todas as ferramentas de escrita falham com o `403` da rota.

| Ferramenta | Finalidade |
|------------|------------|
| `find_contact` | Procura contatos pelo nome. Cada palavra deve corresponder ao nome, nome do meio, sobrenome, nome de solteira ou apelido. Inclui contatos arquivados e não listados. |
| `list_contact_options` | Lista ids de tipos de datas importantes, ocasiões e estados de presentes, tipos de endereço, gêneros, pronomes, tipos de relacionamento e tipos de informação de contato (e-mail, telefone, redes sociais). |
| `create_contact` | Cria um contato. Se `find_contact` encontrar o nome, falha e retorna os candidatos, a menos que `allow_duplicate: true` seja passado. |
| `update_contact` | Altera campos de nome, gênero ou pronome. Campos omitidos mantêm o valor atual. |
| `merge_contacts` | Retorna a pré-visualização da fusão e o seu `review_token`. Com `confirm: true` e esse token, funde o duplicado no contato mantido usando a fusão de contatos existente. A fusão é rejeitada se algum contato mudou após a pré-visualização. |
| `add_note` | Adiciona uma nota para fatos em texto livre. |
| `set_birthday` | Define o aniversário do próprio contato, substituindo um existente. O lembrete anual fica ativo por padrão. |
| `add_important_date` | Adiciona outra data do próprio contato, como um casamento. |
| `add_address`, `add_gift`, `add_relationship` | Adicionam um endereço, um presente ou ideia de presente, ou um relacionamento com outro contato ou pessoa nomeada. |

O resultado de `initialize` também inclui `instructions` para o modelo: pesquisar antes de criar, guardar fatos em texto livre como notas, não registrar datas de outras pessoas no contato, fundir em vez de apagar e perguntar antes de passar `confirm`.

## Confirmação

`execute_action` rejeita ações DELETE e `post_vaults_by_vault_id_contacts` sem `confirm: true`. Nada é executado em uma chamada rejeitada. O sinalizador serve para o modelo perguntar ao usuário primeiro e não substitui as permissões.

## Execução de Ações da API

Toda operação `/api` do backend registrada no Echo é exposta como uma ação MCP. Rotas não-API como `/mcp` e Swagger não são alvos de ação.

`execute_action` não aceita URLs ou SQL arbitrários. O servidor constrói um registro de ações a partir das rotas `/api` registradas do backend e aceita apenas um `action_id` desse registro. Os metadados da ação incluem o método HTTP, modelo de caminho, parâmetros de caminho e se a operação é somente leitura ou destrutiva.

A requisição interna é roteada de volta através dos handlers de API existentes, portanto a validação de requisição normal e as permissões ainda se aplicam. Por exemplo, um Visualizador pode descobrir uma ação de criação de contato, mas executá-la ainda falha porque a rota original `/api/vaults/:vault_id/contacts` requer permissão de Editor.

Exemplo de formato:

```json
{
  "action_id": "post_vaults_by_vault_id_contacts",
  "path_params": {
    "vault_id": "cofre-uuid"
  },
  "body": {
    "first_name": "Alice",
    "last_name": "Example"
  }
}
```

## Busca

`search_bonds` tem escopo de um único cofre e requer acesso de Visualizador a esse cofre. Ele combina:

- o índice de texto completo Bleve existente para contatos e notas;
- consultas GORM fixas para contatos, informações de contato, notas, tarefas, lembretes e datas importantes;
- filtros de linguagem natural estruturados como tarefas atrasadas, tarefas abertas, lembretes de hoje e aniversários do próximo mês.

Bonds não usa embeddings ou busca vetorial para MCP v1. A capacidade de busca informa `semantic_vector_search: false`.

O cliente de IA nunca fornece SQL. SQL é produzido apenas por consultas GORM fixas do lado do servidor, e cada consulta tem escopo definido por verificações de permissão do cofre antes de retornar dados.

## Recursos

`fetch_resource` suporta estas formas de URI:

| Recurso | URI |
|---------|-----|
| Cofre | `bonds://vault/{id}` |
| Contato | `bonds://contact/{id}` |
| Nota | `bonds://note/{id}` |
| Tarefa | `bonds://task/{id}` |
| Lembrete | `bonds://reminder/{id}` |
| Data importante | `bonds://important-date/{id}` |

Cada leitura de recurso verifica acesso de Visualizador ao cofre proprietário. Contatos não listados não são retornados por `fetch_resource`, e recursos anexados apenas a contatos não listados são filtrados.

## Compatibilidade de Clientes

O endpoint MCP é coberto por um teste de integração usando o SDK Go oficial do MCP, `github.com/modelcontextprotocol/go-sdk/mcp`. O teste conecta-se via HTTP, inicializa a versão do protocolo `2025-06-18`, lista ferramentas, cria um contato através de `execute_action`, encontra-o através de `search_bonds` e o lê de volta através de `fetch_resource`.

Para clientes que suportam MCP streamable HTTP, aponte-os para:

```text
https://seu-bonds.example.com/mcp
```

e configure o cabeçalho de token Bearer mostrado acima.

## OpenAPI e CLI

O endpoint `/mcp` é intencionalmente separado do pipeline de geração de cliente OpenAPI REST. Ele não está incluído no cliente de API do frontend gerado e não requer `make gen-api` após alterações apenas no MCP.

MCP v1 não inclui um CLI, um binário MCP independente, busca vetorial, restrição de ferramentas por token ou um log de auditoria específico do MCP. Os feeds existentes do Bonds e a validação do lado da API ainda se comportam normalmente quando ações são executadas através do MCP.
