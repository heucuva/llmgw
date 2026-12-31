# Amazon Bedrock pricing guide

**2026-12-31 | Standard on-demand | USD per million tokens**

Set `pricing_provider: bedrock` and use the exact upstream `model` ID accepted
by your endpoint. The [pricing catalog](bedrock.json) matches that ID, not
the local registration name. Selecting a price does not register a model,
rewrite the request or change its destination. See [provider pricing](../../../docs/configuration.md#provider-pricing)
for configuration and profile overrides.

Use the [standard rates](#standard-rates) for the 34 paired aliases and AWS
IDs, [regional rates](#regional-rates) for direct model IDs, or
[additional gateway rates](#additional-gateway-rates) for 21 aliases priced
from other vendors' public listings. These are estimates, not contract prices.

**Read** means cached input. **Write** means a 30-minute cache write. A dash
means the catalog has no rate for that category, not that it is free. The
catalog has no 12-hour write rates.

## Standard rates

Both IDs on each row select the same rates. **Example** is the estimated USD
cost of one request with 10,000 uncached input tokens and 1,000 output tokens.

| Gateway alias | Bedrock model or inference profile ID | Input | Read | Write | Output | Example |
|---|---|---:|---:|---:|---:|---:|
| `deepseek-r1` | `us.deepseek.r1-v1:0` | 1.35 | - | - | 5.40 | 0.01890 |
| `deepseek-v3-2` | `deepseek.v3.2` | 0.62 | - | - | 1.85 | 0.00805 |
| `glm-4-7` | `zai.glm-4.7` | 0.60 | - | - | 2.20 | 0.00820 |
| `glm-4-7-flash` | `zai.glm-4.7-flash` | 0.07 | - | - | 0.40 | 0.00110 |
| `glm-5` | `zai.glm-5` | 1.00 | - | - | 3.20 | 0.01320 |
| `glm-5.3-bedrock` | `global.zai.glm-5.3` | 1.68 | 0.312 | 2.10 | 5.28 | 0.02208 |
| `glm-5.4-bedrock` | `global.zai.glm-5.4` | 1.40 | 0.26 | 1.75 | 4.40 | 0.01840 |
| `gpt-5.5` | `openai.gpt-5.5` | 5.50 | 0.55 | - | 33.00 | 0.08800 |
| `gpt-5.6-luna` | `global.openai.gpt-5.6-luna` | 0.20 | 0.02 | 0.25 | 1.20 | 0.00320 |
| `gpt-5.6-sol` | `global.openai.gpt-5.6-sol` | 5.00 | 0.50 | 6.25 | 30.00 | 0.08000 |
| `gpt-5.6-terra` | `global.openai.gpt-5.6-terra` | 2.00 | 0.20 | 2.50 | 12.00 | 0.03200 |
| `gpt-6-astra` | `global.openai.gpt-6-astra` | 10.00 | 1.00 | 12.50 | 50.00 | 0.15000 |
| `gpt-6-luna` | `global.openai.gpt-6-luna` | 0.10 | 0.01 | 0.125 | 0.50 | 0.00150 |
| `gpt-6-sol` | `global.openai.gpt-6-sol` | 2.00 | 0.20 | 2.50 | 10.00 | 0.03000 |
| `gpt-6.1-sol` | `global.openai.gpt-6.1-sol` | 2.00 | 0.10 | 2.50 | 10.00 | 0.03000 |
| `gpt-6.1-terra` | `global.openai.gpt-6.1-terra` | 1.00 | 0.05 | 1.25 | 5.00 | 0.01500 |
| `gpt-6.2-astra` | `global.openai.gpt-6.2-astra` | 8.00 | 0.40 | 10.00 | 40.00 | 0.12000 |
| `gpt-6.2-sol` | `global.openai.gpt-6.2-sol` | 2.00 | 0.10 | 2.50 | 10.00 | 0.03000 |
| `gpt-6.3-astra` | `global.openai.gpt-6.3-astra` | 8.00 | 0.40 | 10.00 | 40.00 | 0.12000 |
| `gpt-oss-20b` | `openai.gpt-oss-20b-1:0` | 0.07 | - | - | 0.30 | 0.00100 |
| `gpt-oss-120b` | `openai.gpt-oss-120b-1:0` | 0.15 | - | - | 0.60 | 0.00210 |
| `grok-4.3` | `xai.grok-4.3` | 1.25 | 0.20 | - | 2.50 | 0.01500 |
| `grok-4.6` | `xai.grok-4.6` | 2.20 | 0.55 | - | 6.60 | 0.02860 |
| `grok-4.7` | `global.xai.grok-4.7` | 2.00 | 0.50 | - | 6.00 | 0.02600 |
| `kimi-k3-bedrock` | `global.moonshotai.kimi-k3` | 3.00 | 0.30 | 3.75 | 15.00 | 0.04500 |
| `llama3-3-70b` | `us.meta.llama3-3-70b-instruct-v1:0` | 0.72 | - | - | 0.72 | 0.00792 |
| `minimax-m2` | `minimax.minimax-m2` | 0.30 | - | - | 1.20 | 0.00420 |
| `minimax-m2-5` | `minimax.minimax-m2.5` | 0.30 | - | - | 1.20 | 0.00420 |
| `ministral-3-14b` | `mistral.ministral-3-14b-instruct` | 0.20 | - | - | 0.20 | 0.00220 |
| `mistral-large-3` | `mistral.mistral-large-3-675b-instruct` | 0.50 | - | - | 1.50 | 0.00650 |
| `qwen3-32b` | `qwen.qwen3-32b-v1:0` | 0.15 | - | - | 0.60 | 0.00210 |
| `qwen3-coder-30b-a3b` | `qwen.qwen3-coder-30b-a3b-v1:0` | 0.15 | - | - | 0.60 | 0.00210 |
| `qwen3-coder-next` | `qwen.qwen3-coder-next` | 0.50 | - | - | 1.20 | 0.00620 |
| `qwen3-vl-235b-a22b` | `qwen.qwen3-vl-235b-a22b` | 0.53 | - | - | 2.66 | 0.00796 |

## Long-context rates

For the following 12 models, **more than 272,000 total input tokens** switches
the entire request to long-context rates, including output. Count cached
tokens toward the threshold. At exactly 272,000, use the standard table.
The same rule applies to the paired AWS IDs in that table. A model's maximum
context window is a separate limit.

| Gateway alias | Input | Read | Write | Output |
|---|---:|---:|---:|---:|
| `gpt-5.5` | 11.00 | 1.10 | - | 49.50 |
| `gpt-5.6-luna` | 0.40 | 0.04 | 0.50 | 1.80 |
| `gpt-5.6-sol` | 10.00 | 1.00 | 12.50 | 45.00 |
| `gpt-5.6-terra` | 4.00 | 0.40 | 5.00 | 18.00 |
| `gpt-6-astra` | 20.00 | 2.00 | 25.00 | 75.00 |
| `gpt-6-luna` | 0.20 | 0.02 | 0.25 | 0.75 |
| `gpt-6-sol` | 4.00 | 0.40 | 5.00 | 15.00 |
| `gpt-6.1-sol` | 4.00 | 0.20 | 5.00 | 15.00 |
| `gpt-6.1-terra` | 2.00 | 0.10 | 2.50 | 7.50 |
| `gpt-6.2-astra` | 16.00 | 0.80 | 20.00 | 60.00 |
| `gpt-6.2-sol` | 4.00 | 0.20 | 5.00 | 15.00 |
| `gpt-6.3-astra` | 16.00 | 0.80 | 20.00 | 60.00 |

For example, `gpt-6.3-astra` with 1,000 output tokens and no caching costs
**$2.216** at 272,000 input tokens and **$4.412016** at 272,001.

## Regional rates

These direct model IDs use US in-region pricing. They are distinct from
inference profile IDs with a `global.` or `us.` prefix. Each cell shows
**standard / long-context** rates using the same 272,000-token threshold.
Llama has only a standard rate.

| Direct model ID | Input | Read | Write | Output |
|---|---:|---:|---:|---:|
| `openai.gpt-5.6-luna` | 0.22 / 0.44 | 0.022 / 0.044 | 0.275 / 0.55 | 1.32 / 1.98 |
| `openai.gpt-5.6-sol` | 5.50 / 11.00 | 0.55 / 1.10 | 6.875 / 13.75 | 33.00 / 49.50 |
| `openai.gpt-5.6-terra` | 2.20 / 4.40 | 0.22 / 0.44 | 2.75 / 5.50 | 13.20 / 19.80 |
| `openai.gpt-6-astra` | 11.00 / 22.00 | 1.10 / 2.20 | 13.75 / 27.50 | 55.00 / 82.50 |
| `openai.gpt-6-luna` | 0.11 / 0.22 | 0.011 / 0.022 | 0.1375 / 0.275 | 0.55 / 0.825 |
| `openai.gpt-6-sol` | 2.20 / 4.40 | 0.22 / 0.44 | 2.75 / 5.50 | 11.00 / 16.50 |
| `openai.gpt-6.1-sol` | 2.20 / 4.40 | 0.11 / 0.22 | 2.75 / 5.50 | 11.00 / 16.50 |
| `openai.gpt-6.1-terra` | 1.10 / 2.20 | 0.055 / 0.11 | 1.375 / 2.75 | 5.50 / 8.25 |
| `openai.gpt-6.2-astra` | 8.80 / 17.60 | 0.44 / 0.88 | 11.00 / 22.00 | 44.00 / 66.00 |
| `openai.gpt-6.2-sol` | 2.20 / 4.40 | 0.11 / 0.22 | 2.75 / 5.50 | 11.00 / 16.50 |
| `openai.gpt-6.3-astra` | 8.80 / 17.60 | 0.44 / 0.88 | 11.00 / 22.00 | 44.00 / 66.00 |
| `meta.llama3-3-70b-instruct-v1:0` | 0.72 | - | - | 0.72 |

## Additional gateway rates

These aliases use published vendor prices, not AWS list prices or negotiated
gateway rates. No separate cache-write price is configured for these aliases.

| Gateway alias | Price source | Input | Read | Output |
|---|---|---:|---:|---:|
| `kimi-k3.1-pro` | Fireworks | 2.00 | 0.20 | 10.00 |
| `kimi-k3.1-pro-together` | Together | 2.00 | 0.20 | 10.00 |
| `kimi-k3` | Fireworks | 3.00 | 0.30 | 15.00 |
| `kimi-k3-together` | Together | 3.00 | 0.30 | 15.00 |
| `gemini-4-neon` | Google Global | 3.00 | 0.15 | 15.00 |
| `gemini-4-carbon` | Google Global | 4.00 | 0.20 | 20.00 |
| `gemini-4-argon` | Google Global | 4.00 | 0.20 | 20.00 |
| `gemini-3.8-flash` | Google Global | 1.50 | 0.15 | 7.50 |
| `gemini-3.1-pro-preview` | Google Global | 2.00 | 0.20 | 12.00 |
| `deepseek-v4-1-flash-1214` | Fireworks | 0.15 | 0.003 | 0.60 |
| `deepseek-v4.1-flash-1017` | Fireworks | 0.30 | 0.006 | 1.20 |
| `deepseek-v4.1-flash-1017-together` | Together | 0.30 | 0.006 | 1.20 |
| `deepseek-v4.1-flash` | Fireworks | 0.30 | 0.006 | 1.20 |
| `deepseek-v4.1-flash-together` | Together | 0.30 | 0.006 | 1.20 |
| `deepseek-v4-pro-ga-260813` | BytePlus | 1.32 | 0.044 | 3.96 |
| `glm-5.3` | Fireworks | 1.40 | 0.26 | 4.40 |
| `glm-5.3-together` | Together | 1.26 | 0.234 | 3.96 |
| `glm-5.3-flash` | Fireworks | 0.15 | 0.03 | 0.50 |
| `glm-5.3-flash-together` | Together | 0.15 | 0.03 | 0.50 |
| `glm-5-2-260617` | BytePlus | 1.40 | 0.26 | 4.40 |
| `minimax-m4` | Fireworks | 0.80 | 0.05 | 3.10 |

For `gemini-3.1-pro-preview`, use the [profile override](../../../docs/configuration.md#provider-pricing)
to apply $4.00 input, $0.40 read and $18.00 output to the entire request above
200,000 input tokens. The catalog alone does not apply this threshold.
Gemini 3.8 Flash uses its regular price before the promotional credit ending
December 31, 2026. DeepSeek Pro uses the full rate without off-peak discounts.

Sources: [Fireworks](https://fireworks.ai/pricing), [Fireworks serverless](https://docs.fireworks.ai/serverless/pricing),
[Together](https://www.together.ai/pricing), [Google Cloud](https://cloud.google.com/vertex-ai/generative-ai/pricing)
and [BytePlus ModelArk](https://docs.byteplus.com/en/docs/ModelArk/1544106).

## Reading an estimate

Subtract cache reads and writes from total input before pricing regular input.
Multiply each token count by its rate, add the products and divide by 1,000,000.
For `glm-5.4-bedrock`, 10,000 input tokens including 2,000 reads and 1,000 writes,
plus 1,000 output tokens, cost **$0.01647**:

```text
(7000 * 1.40 + 2000 * 0.26 + 1000 * 1.75 + 1000 * 4.40) / 1000000
```

Profile rates take precedence. Check `unpriced_tokens` and `missing_usage`
before treating an estimate as complete.

## Pricing basis

- `global.` IDs use Global cross-region pricing. `us.` IDs use US cross-region
  pricing. Direct AWS IDs assume US commercial in-region pricing, using US East
  where regional rates apply.
- Actual routing, negotiated rates, surcharges and discounts can change the bill.
  Priority, Flex, Batch, provisioned throughput and GovCloud are excluded.
- Sources: [Amazon Bedrock pricing](https://aws.amazon.com/bedrock/pricing/),
  [US East (N. Virginia) AWS Price List snapshot](https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonBedrock/20261229164034/us-east-1/index.json)
  (multiply per-1K rates by 1,000), [GPT-5.5](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-openai-gpt-55.html),
  [GPT-5.6 Luna](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-openai-gpt-56-luna.html),
  [Grok 4.3](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-xai-grok-4-3.html),
  [Grok 4.6](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-xai-grok-4-6.html)
  and [Grok 4.7](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-xai-grok-4-7.html).
- When rates change, update the affected IDs in [the catalog](bedrock.json)
  and the corresponding rows here. Restart llmgw after editing installed prices.