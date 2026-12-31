const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const sourcePath = path.resolve(__dirname, "../../../resources/public/js/orchestrator.js");
const source = fs.readFileSync(sourcePath, "utf8");
const sandbox = {
  document: {},
  window: {},
  $: function() {
    return {ready: function() {}};
  },
};

vm.runInNewContext(source, sandbox, {filename: sourcePath});

function escapeText(value) {
  return String(value).replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll('"', "&quot;");
}

// Enough of jQuery to see what is text or an attribute, and what is markup.
function fakeJQuery(markup) {
  const tag = /^<([a-z]+)\/>$/.exec(markup)[1];
  const element = {
    attributes: "",
    content: "",
    addClass(value) { return element.attr("class", value); },
    attr(name, value) { element.attributes += ` ${name}="${escapeText(value)}"`; return element; },
    text(value) { element.content = escapeText(value); return element; },
    append(...children) { element.content += children.map(child => child.html()).join(""); return element; },
    html() { return `<${tag}${element.attributes}>${element.content}</${tag}>`; },
  };
  return element;
}

const downtimed = {
  DowntimeOwner: "dba",
  DowntimeReason: "disk swap",
  DowntimeEndTimestamp: "2027-01-01T09:00:00Z",
};

test("the server dialog says who set the downtime and until when", function() {
  const html = sandbox.buildDowntimeSummary(fakeJQuery, downtimed).html();
  assert.match(html, /Downtimed by .*<strong>dba<\/strong>.* until 2027-01-01T09:00:00Z/);
});
