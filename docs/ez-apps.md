# Use ezllm with ezcode and ezharness

[ezcode](https://github.com/c4lyp5o/ezcode) reviews code in your terminal. ezharness is an
agent for your terminal, browser and phone. Both notice when they talk to ezllm, and then set
themselves up from it: the model's context window, its effort levels and what each request
costs.

You need ezllm 2.7 or newer, already running ([quick start](../README.md#quick-start)), and
ezcode 0.6 or ezharness 0.5, or newer.

## 1. Make a key for the app

Give each app its own key, so you can tell their usage apart.

1. In the dashboard, open **Connect** and choose **＋ Create key**.
2. Enter a name, such as `ezcode`. Keep the **Inference** role.
3. Choose **Create key** and copy the key. You see it once.

## 2. Say how much the model can hold

The apps shorten a long conversation before it stops fitting. They get the size from here.

- **For a combo:** in **Combos**, choose **Edit** on the combo, open **Advanced** and set
  **Context size (tokens)**.
- **For one model:** in **Providers**, open the provider, choose **Edit & keys** and set
  **Context window (tokens)**. It counts for all models of that provider.

Use the smallest window of the models in a combo. If you leave it out, the apps use
200,000 tokens.

## 3. Point the app at ezllm

Pick your app. The model is a combo's name, such as `coder`, or a full model ID, such as
`myprovider/model-name`. If ezllm runs on another computer, use its address instead of
`http://127.0.0.1:20129`.

### ezcode

Set these lines in `~/.config/ezcode/config`. On Windows, it's
`%APPDATA%\ezcode\config`.

```ini
base_url = http://127.0.0.1:20129/v1
api_key = YOUR_EZLLM_KEY
model = coder
```

Start `ezcode` in a git repository, press `a`, type `hi` and press `Enter`.

You should see the answer, and `ezllm` in the top border of the panel.

### ezharness

Set these lines in `~/.ezharness/.env`:

```sh
EZHARNESS_BASE_URL=http://127.0.0.1:20129/v1
EZHARNESS_API_KEY=YOUR_EZLLM_KEY
EZHARNESS_MODEL=coder
```

Then check them. This sends one short request.

```sh
ezharness doctor --check-model
```

You should see `ok` next to `model_connection`, and next to `ezllm`:
`The endpoint is ezllm: ezharness uses its model details, request ids and costs.`

If the Matrix gateway is running, restart it. It reads these settings when it starts.

## What you get

| | ezcode | ezharness |
|---|---|---|
| Context window from ezllm | Yes, unless you set `ai_context` | Yes, unless you set `EZHARNESS_AI_CONTEXT` |
| An effort level the model takes | Yes, the nearest one | Yes, the nearest one |
| Cost | In the panel's top border, such as `ezllm $0.42` | `/cost` in the terminal, `!cost` in chat |
| A warning near the key's spend cap | No | Yes. With nobody there, it finishes the step and stops |

Costs come from ezllm's price list. A model without a price isn't counted, so the total can
be too low. [Set a price](pricing-runbook.md#set-a-price-yourself)

To set a spend cap, open **Connect**, choose **Policy** on the key and fill in
**Spend cap (USD)**.

## Find a request that failed

An error ends with ezllm's id for the request, such as `(ezllm call c_8f3a…)`.

1. In the dashboard, open **Analytics**, then **Requests**.
2. Paste the id into **Request id** and press Enter. You can paste the whole error text.

You should see the request, opened, with the provider's own answer. A request that was tried
again can have more than one row.

## Not working?

| You see | Do this |
|---|---|
| `HTTP 401` | Check the key: it's missing, wrong or turned off |
| `HTTP 404` | Check the model's name. A single model needs its provider in front: `myprovider/model-name` |
| `ezllm doesn't list the model for this API key` | Open **Connect**, choose **Policy** on the key, and add the model to **Allowed models**, or leave that empty |
| `The endpoint is not ezllm 2.7 or newer` | [Update ezllm](upgrading.md), or check that the address is ezllm's and ends in `/v1` |
| The cost stays at zero, or is missing | The model has no price. [Set one](pricing-runbook.md#set-a-price-yourself) |
| The app fills the wrong context window | An older setting in the app wins. Remove `ai_context` or `EZHARNESS_AI_CONTEXT` |

**How it works**: [Apps that know ezllm](API.md#apps-that-know-ezllm), for your own apps too.
