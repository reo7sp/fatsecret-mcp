# fatsecret-mcp

An MCP server for reading and editing your FatSecret food diary, searching diary history and private foods, and creating, updating, or deleting private foods.

Public catalog search is unavailable. To log an existing catalog food with an unknown `food_id`, add it manually in the FatSecret app.


## Usage

1. **Run your own server.** Set these environment variables for Docker Compose.

   | Variable | Value |
   | --- | --- |
   | `MCP_PUBLIC_URL` | Your public HTTPS endpoint ending in `/mcp`, for example `https://mcp.example.com/mcp`. |
   | `POSTGRES_PASSWORD` | A strong random password for PostgreSQL. |
   | `SESSION_KEY` | A persistent Base64-encoded 32-byte key. Generate it once with `openssl rand -base64 32`. |

   From the repository root, run:

   ```sh
   docker compose up -d
   ```

   Docker Compose starts three services.

   - `app` runs the MCP server at `127.0.0.1:8000` by default.
   - `postgres` stores sessions, encrypted FatSecret cookies, and OAuth data in a persistent volume.
   - `redis` holds temporary locks for FatSecret writes.

   Configure your HTTPS reverse proxy to forward your domain to `127.0.0.1:8000`, including the OAuth routes. Keep `/metrics` private.

2. In [ChatGPT Plugins](https://chatgpt.com/plugins), click **+** and choose **Add custom MCP server**.

   ![Add a custom MCP server in ChatGPT](docs/images/01_chatgpt_setup.png)

3. Name it **FatSecret**, set **Server URL** to the same URL you set in `MCP_PUBLIC_URL`, and select **OAuth**. Leave the client ID and secret blank, then create and install the plugin.

   ![Configure the FatSecret MCP server URL and OAuth](docs/images/02_chatgpt_setup.png)

4. Connect the plugin when prompted. Keep the **Connect FatSecret to ChatGPT** page open.

   ![FatSecret authorization form](docs/images/03_auth.png)

5. Sign in to the [FatSecret food diary](https://foods.fatsecret.com/Diary.aspx). In your browser's developer tools, open **Network** and reload the diary. Select the diary request, copy the full **Cookie** value from **Request Headers**, and paste it into the authorization form. Click **Save FatSecret session**.

   ![Find the Cookie header in the FatSecret diary request](docs/images/04_auth.png)

6. Use the plugin in a chat to log a meal.

   ![Example of logging food with FatSecret in ChatGPT](docs/images/05_example.png)


After a server update, open the FatSecret connection in ChatGPT Plugins, select **Refresh**, and start a new chat to use the updated tool fields.


## Logout

1. Ask ChatGPT for a FatSecret cookie update link.

   ![Request a FatSecret cookie update link in ChatGPT](docs/images/06_logout.png)

2. Open the link and select **Remove cookie and sign out**. This clears the saved FatSecret cookie. The ChatGPT plugin stays connected, so you can request a new link to sign in again.

   ![Remove the saved FatSecret cookie](docs/images/07_logout.png)


## MCP tools

| Tool | Description |
| --- | --- |
| `create_diary_entry` | Logs an existing food by ID or creates and logs a food from nutrition values per serving. Returns portion options when a choice is required. |
| `list_diary_entries` | Lists diary entries for a date, including their meal, quantity, portion label, and available calories and macronutrients for the amount eaten. |
| `update_diary_entry` | Edits a diary entry's name, meal, quantity, or portion. |
| `delete_diary_entry` | Removes an entry from the diary. |
| `search_foods` | Searches private foods and diary history by name or brand and returns food IDs, brands, and available portions. |
| `update_custom_food` | Edits a private food in place, including its brand, sharing, serving, nutrition, tags, and notes, and returns the saved values. |
| `delete_custom_food` | Removes a private food from My Custom Foods. |
| `get_cookie_update_link` | Generates a one-time link to replace or remove the saved FatSecret cookie. |
