// The agent detail tab links to the full list after the twentieth run.
describe("Run search links", () => {
  const agent = { metadata: { name: "writer" }, spec: { agents: {} } };

  beforeEach(() => {
    const runs = Array.from({ length: 22 }, (_, i) => ({
      metadata: { name: `run-${i}`, creationTimestamp: new Date(2026, 0, i + 1).toISOString() },
      spec: { agentRef: i === 21 ? "reviewer" : "writer", task: `Check item ${i}` },
      status: { phase: "Succeeded" },
    }));
    cy.intercept("GET", "/api/v1/**", { body: [] });
    cy.intercept("GET", "/api/v1/capabilities*", { body: { celln: { available: true } } });
    cy.intercept("GET", "/api/v1/agents*", { body: [agent] });
    cy.intercept("GET", "/api/v1/agents/writer*", { body: agent });
    cy.intercept("GET", "/api/v1/runs*", { body: runs });
  });

  it("opens all matching runs from the agent tab and lets the user clear the filter", () => {
    cy.visit("/agents/writer?tab=runs");
    cy.contains("a", "View all runs").click();
    cy.location("pathname").should("eq", "/runs");
    cy.get('input[placeholder="Search runs…"]').should("have.value", "writer");
    cy.get("tbody tr").should("have.length", 21);
    cy.get("tbody").should("not.contain.text", "reviewer");
    cy.get('input[placeholder="Search runs…"]').clear();
    cy.get("tbody tr").should("have.length", 22);
    cy.location("search").should("eq", "");
    cy.go("back");
    cy.location("pathname").should("eq", "/agents/writer");
  });

  it("preserves search when consuming a create link and when editing the filter", () => {
    cy.visit("/runs?create=1&agent=writer&search=Check%20item%2021&view=all");
    cy.get('[role="dialog"]').should("contain.text", "Create Run").and("contain.text", "writer");
    cy.get("body").type("{esc}");
    cy.location("search").should("not.contain", "create=").and("not.contain", "agent=");
    cy.get('input[placeholder="Search runs…"]').should("have.value", "Check item 21");
    cy.get("tbody tr").should("have.length", 1).and("contain.text", "reviewer");
    cy.get('input[placeholder="Search runs…"]').clear().type("writer");
    cy.location("search").should("contain", "search=writer").and("contain", "view=all");
    cy.reload();
    cy.get("tbody tr").should("have.length", 21);
    cy.get('[role="dialog"]').should("not.exist");
  });
});

export {};
