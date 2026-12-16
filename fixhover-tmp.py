import sys
p="e2e/ui.spec.js"; t=open(p).read()
i=t.index("test('compose emoji drawer supports search/multi-pick"); j=t.index("\ntest(",i+10)
b=t[i:j]
a="  const firstMsg = page.locator('#messages-area .msg').first();\n"
assert b.count(a)==1
b=b.replace(a,a+"""  // A send above can take the thread back to the bottom after the hover, so
  // hover again until the click lands.
  const clickOnFirstMsg = button => expect(async () => {
    await firstMsg.hover();
    await firstMsg.locator(button).click({ timeout: 500 });
  }).toPass();
""")
for x in ("react","reply","forward"):
    o=f"  await firstMsg.hover();\n  await firstMsg.locator('.action-{x}').click();\n"; assert b.count(o)==1,x
    b=b.replace(o,f"  await clickOnFirstMsg('.action-{x}');\n")
open(p,"w").write(t[:i]+b+t[j:])
