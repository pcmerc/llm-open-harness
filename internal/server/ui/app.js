// Entry point: registers every view, then starts the router.
"use strict";

import { setUnauthorizedHandler } from "./lib.js";
import { state, render, startKeyboard, go } from "./shell.js";
import "./views/account.js";
import "./views/git.js";
import "./views/new.js";
import "./views/session.js";
import "./views/search.js";
import "./views/projects.js";
import "./views/library.js";
import "./views/skills.js";
import "./views/plugins.js";
import "./views/scheduled.js";
import "./views/explore.js";
import "./views/chat.js";
import "./views/artifacts.js";
import "./views/chatprojects.js";
import "./views/assistants.js";
import "./views/security.js";
import "./views/chatmemory.js";
import "./views/help.js";

setUnauthorizedHandler(() => { state.me = null; go("#/login"); });
startKeyboard();
window.addEventListener("hashchange", render);
render();
