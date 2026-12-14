const shop = db.getSiblingDB("shop");
shop.orders.insertMany([
  { _id: 1, item: "alpha", qty: 2 },
  { _id: 2, item: "beta", qty: 5 },
  { _id: 3, item: "gamma", qty: 1 },
  { _id: 4, item: "delta", qty: 7 },
]);
shop.orders.createIndex({ item: 1 }, { name: "item_1" });
shop.customers.insertMany([
  { _id: "c1", name: "Ada" },
  { _id: "c2", name: "Grace" },
]);
shop.profiles.insertOne({ _id: "p1", active: true });
shop.createUser({
  user: "dmsx",
  pwd: "dmsx-mongo-app-secret",
  roles: [{ role: "readWrite", db: "shop" }],
});

const restored = db.getSiblingDB("shop_restored");
restored.createUser({
  user: "dmsx",
  pwd: "dmsx-mongo-app-secret",
  roles: [{ role: "readWrite", db: "shop_restored" }],
});
